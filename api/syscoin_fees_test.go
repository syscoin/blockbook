//go:build unittest

package api

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	sys "github.com/trezor/blockbook/bchain/coins/sys"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
	"github.com/trezor/blockbook/tests/dbtestdata"
)

type syscoinFeeChain struct {
	bchain.BlockChain
	txid string
}

func (c *syscoinFeeChain) GetBlockInfo(string) (*bchain.BlockInfo, error) {
	return &bchain.BlockInfo{Txids: []string{c.txid}}, nil
}
func (c *syscoinFeeChain) GetTransactionSpecific(*bchain.Tx) (json.RawMessage, error) {
	return json.RawMessage(`{"vsize":200}`), nil
}

func indexedSyscoinWorker(t *testing.T) (*Worker, *syscoinFeeChain) {
	t.Helper()
	parser := sys.NewSyscoinParser(sys.GetChainParams("main"), &btc.Configuration{BlockAddressesToKeep: 10})
	chain, err := dbtestdata.NewFakeBlockChain(parser)
	require.NoError(t, err)
	d, err := db.NewRocksDB(t.TempDir(), 100000, -1, parser, nil, true)
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	state, err := d.LoadInternalState(&common.Config{CoinName: "coin-unittest"})
	require.NoError(t, err)
	d.SetInternalState(state)
	fake := &syscoinFeeChain{BlockChain: chain}
	metrics, err := common.GetMetrics("Syscoin-" + t.Name())
	require.NoError(t, err)
	w, err := NewWorker(d, fake, nil, nil, metrics, state, nil)
	require.NoError(t, err)
	return w, fake
}
func TestSyscoinRedemptionFees(t *testing.T) {
	w, fake := indexedSyscoinWorker(t)
	d := w.db
	output := func(n uint32, amount int64) bchain.Vout {
		return bchain.Vout{N: n, ValueSat: *big.NewInt(amount), ScriptPubKey: bchain.ScriptPubKey{Hex: "0014" + strings.Repeat("11", 20)}}
	}

	// Supply already decoded UTXOs, just as the parser hands them to RocksDB.
	var prev string
	for i, c := range []struct {
		version  int32
		released int64
	}{
		{2, 0}, {138, 100000000}, {138, 1000}, {128, 100000000}, {0x7400, 100000000},
	} {
		name := fmt.Sprintf("version %d releasing %d", c.version, c.released)
		h := uint32(i + 1)
		credit := bchain.Tx{Txid: fmt.Sprintf("%064x", 100+i), Version: 2, Vin: []bchain.Vin{{Coinbase: "01"}}, Vout: []bchain.Vout{output(0, 100000)}}
		spend := bchain.Tx{Txid: fmt.Sprintf("%064x", 200+i), Version: c.version, Confirmations: 1, Vin: []bchain.Vin{{Txid: credit.Txid}}, Vout: []bchain.Vout{output(0, c.released), output(1, 98000), {N: 2, ScriptPubKey: bchain.ScriptPubKey{Hex: "6a00"}}}}
		block := &bchain.Block{BlockHeader: bchain.BlockHeader{Height: h, Hash: fmt.Sprintf("f%063x", 300+i), Prev: prev}, Txs: []bchain.Tx{credit, spend}}
		require.NoError(t, d.ConnectBlock(block))
		prev = block.Hash
		fake.txid = spend.Txid
		ta, err := d.GetTxAddresses(spend.Txid)
		require.NoError(t, err)
		require.NotNil(t, ta)
		require.Equal(t, c.version, ta.Version)
		bi, err := d.GetBlockInfo(h)
		require.NoError(t, err)
		require.NotNil(t, bi)
		full, err := w.GetTransactionFromBchainTx(&spend, int(h), false, false, nil)
		require.NoError(t, err)
		pending, err := w.GetTransactionFromMempoolTx(&bchain.MempoolTx{Version: c.version, Txid: spend.Txid, Vout: spend.Vout, Vin: []bchain.MempoolVin{{Vin: spend.Vin[0], ValueSat: credit.Vout[0].ValueSat, AddrDesc: ta.Inputs[0].AddrDesc}}})
		require.NoError(t, err)
		light := w.txFromTxAddress(spend.Txid, ta, bi, h, nil)
		parent, err := d.GetTxAddresses(credit.Txid)
		require.NoError(t, err)
		parentView := w.txFromTxAddress(credit.Txid, parent, bi, h, nil)
		for _, test := range []struct {
			output Vout
			spent  bool
		}{{parentView.Vout[0], true}, {full.Vout[0], false}} {
			view, err := json.Marshal(test.output)
			require.NoError(t, err)
			if test.spent {
				require.Contains(t, string(view), `"spentIndex":0`)
			} else {
				require.NotContains(t, string(view), `"spentIndex"`)
			}
		}
		stats, err := w.GetFeeStats(block.Hash)
		require.NoError(t, err)
		for _, result := range []*Tx{full, pending, light} {
			require.Equal(t, c.released+98000, (*big.Int)(result.ValueOutSat).Int64(), name)
			require.Equal(t, int64(2000), (*big.Int)(result.FeesSat).Int64(), name)
		}
		require.Equal(t, int64(2000), (*big.Int)(stats.TotalFeesSat).Int64(), name)
		require.Equal(t, int64(10000), stats.AverageFeePerKb, name)
	}
}

func TestSyscoinNetAssetDirection(t *testing.T) {
	w, _ := indexedSyscoinWorker(t)
	value := func(n int64) *Amount { return (*Amount)(big.NewInt(n)) }
	spt := func(n int64) *AssetInfo { return &AssetInfo{AssetGuid: "123456", ValueSat: value(n)} }
	tx := &Tx{Vin: []Vin{{AddrDesc: []byte("a"), ValueSat: value(10000), AssetInfo: spt(10)}, {AddrDesc: []byte("b"), ValueSat: value(10000), AssetInfo: spt(10)}}, Vout: []Vout{{AddrDesc: []byte("a"), ValueSat: value(9000), AssetInfo: spt(5)}, {AddrDesc: []byte("b"), ValueSat: value(9000), AssetInfo: spt(15)}}}
	for key, dir := range map[string]string{"a": "sent", "b": "received"} {
		view := w.summarizeTxForAccount(tx, map[string]struct{}{key: {}})
		require.Equal(t, "sent", view.Direction)
		require.Len(t, view.AccountAssetTransfers, 1)
		require.Equal(t, dir, view.AccountAssetTransfers[0].Direction)
		require.Equal(t, "5", view.AccountAssetTransfers[0].Value.String())
	}
	require.Empty(t, w.summarizeTxForAccount(tx, map[string]struct{}{"a": {}, "b": {}}).AccountAssetTransfers)
}

type syscoinPendingAssets struct {
	bchain.Mempool
	entries bchain.MempoolTxidEntries
}

func (m *syscoinPendingAssets) GetTxAssets(uint64) bchain.MempoolTxidEntries { return m.entries }

func TestSyscoinAssetHistoryPage(t *testing.T) {
	w, _ := indexedSyscoinWorker(t)
	pending := &syscoinPendingAssets{Mempool: &pagingMempool{}}
	w.mempool = pending
	chain := &pagingChain{BlockChain: w.chain, txs: make(map[string]*bchain.Tx)}
	w.chain = chain
	var err error
	w.txCache, err = db.NewTxCache(w.db, chain, w.metrics, w.is, false)
	require.NoError(t, err)
	var prev string
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("%064x", i)
		tx := bchain.Tx{Version: 142, Txid: id, Vin: []bchain.Vin{{Coinbase: "01"}}, Vout: []bchain.Vout{{ScriptPubKey: bchain.ScriptPubKey{Hex: "0014" + strings.Repeat("22", 20)}, AssetInfo: &bchain.AssetInfo{AssetGuid: 123456, ValueSat: big.NewInt(1)}}}}
		if i <= 3 {
			block := &bchain.Block{BlockHeader: bchain.BlockHeader{Height: uint32(i), Hash: fmt.Sprintf("c%063x", i), Prev: prev}, Txs: []bchain.Tx{tx}}
			require.NoError(t, w.db.ConnectBlock(block))
			prev = block.Hash
		} else {
			chain.txs[id] = &tx
			pending.entries = append(pending.entries, bchain.MempoolTxidEntry{Txid: id})
		}
	}
	for i, ids := range [][]int{{4, 5}, {3, 2}, {1}, {1}} {
		asset, err := w.GetAsset("123456", i+1, 2, AccountDetailsTxidHistory, &AddressFilter{FromHeight: 1, Vout: AddressFilterVoutOff})
		require.NoError(t, err)
		require.Len(t, asset.Txids, len(ids))
		for j, id := range ids {
			require.Equal(t, fmt.Sprintf("%064x", id), asset.Txids[j])
		}
		require.Equal(t, min(3, i+1), asset.Page)
		if i < 2 {
			require.Equal(t, -1, asset.TotalPages)
		} else {
			require.Equal(t, 3, asset.TotalPages)
		}
	}
	ad := &xpubAddress{addrDesc: append([]byte{0, 20}, make([]byte, 20)...), balance: &db.AddrBalance{}}
	mem := map[string]*syscoinTokenMempoolInfo{"123456": {unconfirmedTxs: 1, valueSat: big.NewInt(5)}}
	tokens, history, err := w.assetTokensFromXpubAddress(&xpubData{}, ad, 0, 0, AccountDetailsTokenBalances, mem)
	require.NoError(t, err)
	require.Len(t, tokens, 1)
	require.Zero(t, history)
	require.Equal(t, "5", tokens[0].UnconfirmedBalanceSat.String())
}
