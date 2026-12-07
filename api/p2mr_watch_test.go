//go:build unittest

package api

import (
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	sys "github.com/trezor/blockbook/bchain/coins/sys"
	"github.com/trezor/blockbook/db"
)

func TestP2MRWatchAccountShowsReceiveAndChange(t *testing.T) {
	w := setupXpubRaceWorker(t)
	w.chainParser = sys.NewSyscoinParser(sys.GetChainParams("regtest"), &btc.Configuration{})
	const genesis = "28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194"
	unused, receive, change := strings.Repeat("11", 32), strings.Repeat("22", 32), strings.Repeat("33", 32)
	desc := "p2mrw1:" + genesis + ":40:60:" + unused + receive + ":" + change
	height, prev, err := w.db.GetBestBlock()
	require.NoError(t, err)
	credit := bchain.Tx{Txid: strings.Repeat("de", 32), Version: 2, Vin: []bchain.Vin{{Coinbase: "01"}}}
	for i, root := range []string{receive, change} {
		credit.Vout = append(credit.Vout, bchain.Vout{N: uint32(i), ValueSat: *big.NewInt(int64(i+1) * 100), ScriptPubKey: bchain.ScriptPubKey{Hex: "5220" + root}})
	}
	block := &bchain.Block{BlockHeader: bchain.BlockHeader{Height: height + 1, Hash: strings.Repeat("ed", 32), Prev: prev}, Txs: []bchain.Tx{credit}}
	require.NoError(t, w.db.ConnectBlock(block))
	result, err := w.GetXpubAddress(desc, 1, 10, AccountDetailsTokenBalances, &AddressFilter{Vout: AddressFilterVoutOff, OnlyConfirmed: true, TokensToReturn: TokensToReturnDerived}, 1, "")
	require.NoError(t, err)
	require.Equal(t, "300", result.BalanceSat.String())
	require.Len(t, result.Tokens, 3)
	utxos, err := w.GetXpubUtxo(desc, true, 1)
	require.NoError(t, err)
	var paths []string
	for _, u := range utxos {
		paths = append(paths, u.Path)
	}
	require.ElementsMatch(t, []string{"p2mr/0/41", "p2mr/1/60"}, paths)
	history, err := w.GetXpubAddress(desc, 1, 10, AccountDetailsTxidHistory, &AddressFilter{Vout: AddressFilterVoutOff, OnlyConfirmed: true}, 1, "")
	require.NoError(t, err)
	require.Equal(t, []string{credit.Txid}, history.Txids)

	alias := strings.Replace(desc, ":40:60:", ":2:9:", 1)
	page, err := w.GetXpubUtxo(alias, true, 99)
	require.NoError(t, err)
	paths = nil
	for _, u := range page {
		paths = append(paths, u.Path)
	}
	require.ElementsMatch(t, []string{"p2mr/0/3", "p2mr/1/9"}, paths)
	xd, err := w.chainParser.ParseXpub(alias)
	require.NoError(t, err)
	cachedXpubsMux.Lock()
	summary, cached := cachedXpubs[xd.ScanKey]
	full, fullCached := cachedXpubs[xd.ScanKey+":utxo"]
	_, raw := cachedXpubs[desc]
	cachedXpubsMux.Unlock()
	require.True(t, cached)
	require.True(t, fullCached)
	require.Empty(t, summary.addresses[0][1].balance.Utxos)
	require.Len(t, full.addresses[0][1].balance.Utxos, 1)
	require.False(t, raw)
	budget := &db.ScanBudget{Bytes: 1, Err: ErrWatchPageTooLarge}
	_, err = w.db.GetAddrDescBalanceBudget(xd.Windows[0].Scripts[1], db.AddressBalanceDetailUTXO, budget)
	require.ErrorIs(t, err, ErrWatchPageTooLarge)
	visited := false
	err = w.db.GetAddrDescTransactionsBudget(xd.Windows[0].Scripts[1], 0, height+1, func(string, uint32, []int32) error { visited = true; return nil }, budget)
	require.ErrorIs(t, err, ErrWatchPageTooLarge)
	require.False(t, visited)

	second := credit
	second.Txid = strings.Repeat("bc", 32)
	next := &bchain.Block{BlockHeader: bchain.BlockHeader{Height: height + 2, Hash: strings.Repeat("ba", 32), Prev: block.Hash}, Txs: []bchain.Tx{second}}
	require.NoError(t, w.db.ConnectBlock(next))
	for i, id := range []string{second.Txid, credit.Txid} {
		history, err := w.GetXpubAddress(alias, i+1, 1, AccountDetailsTxidHistory, &AddressFilter{Vout: AddressFilterVoutOff, OnlyConfirmed: true}, 99, "")
		require.NoError(t, err)
		require.Equal(t, []string{id}, history.Txids)
	}
}

func TestP2MRWatchMempoolBudget(t *testing.T) {
	w := setupXpubRaceWorker(t)
	w.chainParser = sys.NewSyscoinParser(sys.GetChainParams("regtest"), &btc.Configuration{})
	desc := "p2mrw1:28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194:0:0:" + strings.Repeat("11", 32) + ":" + strings.Repeat("22", 32)
	w.mempool = &pagingMempool{entries: make([]bchain.Outpoint, watchMempoolOutpoints+1)}
	for _, detail := range []AccountDetails{AccountDetailsBasic, AccountDetailsTxidHistory} {
		result, err := w.GetXpubAddress(desc, 1, 10, detail, nil, 0, "")
		require.ErrorIs(t, err, ErrWatchPageTooLarge)
		require.Nil(t, result)
	}
	utxos, err := w.GetXpubUtxo(desc, false, 0)
	require.ErrorIs(t, err, ErrWatchPageTooLarge)
	require.Nil(t, utxos)
	_, err = w.GetXpubUtxo(desc, true, 0)
	require.NoError(t, err)
	// Each branch fits in isolation. Repeated outpoints still consume copy work.
	w.mempool = &pagingMempool{entries: make([]bchain.Outpoint, watchMempoolOutpoints/2+1)}
	_, err = w.GetXpubAddress(desc, 1, 10, AccountDetailsBasic, nil, 0, "")
	require.ErrorIs(t, err, ErrWatchPageTooLarge)
}
