//go:build unittest

package api

import (
	"errors"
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
	for index, count := range []int{1, 1, 0} {
		page, err := w.GetXpubAddress(desc, 1, 10, AccountDetailsTxidHistory, &AddressFilter{OnlyConfirmed: true, Vout: index}, 1, "")
		require.NoError(t, err)
		require.Len(t, page.Txids, count)
	}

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

type watchPagingMempool struct {
	pagingMempool
	byAddress map[string][]bchain.Outpoint
	times     map[string]uint32
}

func (m *watchPagingMempool) GetAddrDescTransactionsBounded(addr bchain.AddressDescriptor, budget *bchain.MempoolOutpointBudget) ([]bchain.Outpoint, error) {
	entries := m.byAddress[string(addr)]
	if err := budget.Charge(len(entries)); err != nil {
		return nil, err
	}
	return entries, nil
}

func (m *watchPagingMempool) GetTransactionTime(txid string) uint32 { return m.times[txid] }

type watchPagingChain struct {
	*pagingChain
	loads          map[string]int
	dropSecondLoad string
	lookupErrors   map[string]error
}

func (c *watchPagingChain) GetTransaction(txid string) (*bchain.Tx, error) {
	c.loads[txid]++
	if err := c.lookupErrors[txid]; err != nil {
		return nil, err
	}
	if txid == c.dropSecondLoad && c.loads[txid] == 2 {
		return nil, bchain.ErrTxNotFound
	}
	return c.pagingChain.GetTransaction(txid)
}

func TestP2MRWatchRichHistoryPages(t *testing.T) {
	w := setupXpubRaceWorker(t)
	w.chainParser = sys.NewSyscoinParser(sys.GetChainParams("regtest"), &btc.Configuration{})
	receive, change := strings.Repeat("22", 32), strings.Repeat("33", 32)
	desc := "p2mrw1:28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194:40:60:" + receive + ":" + change
	xd, err := w.chainParser.ParseXpub(desc)
	require.NoError(t, err)
	vout := func(n uint32, value int64, root string) bchain.Vout {
		return bchain.Vout{N: n, ValueSat: *big.NewInt(value), ScriptPubKey: bchain.ScriptPubKey{Hex: "5220" + root}}
	}
	height, previous, err := w.db.GetBestBlock()
	require.NoError(t, err)
	confirmed := bchain.Tx{Txid: strings.Repeat("11", 32), Version: 2, Vin: []bchain.Vin{{Coinbase: "01"}}, Vout: []bchain.Vout{vout(0, 100, receive)}}
	require.NoError(t, w.db.ConnectBlock(&bchain.Block{
		BlockHeader: bchain.BlockHeader{Height: height + 1, Hash: strings.Repeat("ed", 32), Prev: previous},
		Txs:         []bchain.Tx{confirmed},
	}))

	first, second := strings.Repeat("ff", 32), strings.Repeat("aa", 32)
	w.mempool = &watchPagingMempool{
		byAddress: map[string][]bchain.Outpoint{
			string(xd.Windows[0].Scripts[0]): {{Txid: first, Vout: 0}, {Txid: first, Vout: -1}},
			string(xd.Windows[1].Scripts[0]): {{Txid: second, Vout: 0}, {Txid: first, Vout: 1}},
		},
		times: map[string]uint32{first: 50, second: 50}, // Equal timestamps tie-break by txid.
	}
	chain := &watchPagingChain{
		pagingChain: &pagingChain{BlockChain: w.chain, txs: map[string]*bchain.Tx{
			first:  {Txid: first, Version: 2, Vin: []bchain.Vin{{Txid: confirmed.Txid, Vout: 0}}, Vout: []bchain.Vout{vout(0, 70, receive), vout(1, 20, change)}},
			second: {Txid: second, Version: 2, Vin: []bchain.Vin{{Coinbase: "01"}}, Vout: []bchain.Vout{vout(0, 30, change)}},
		}},
		loads: make(map[string]int),
	}
	w.chain = chain
	w.txCache, err = db.NewTxCache(w.db, chain, w.metrics, w.is, false)
	require.NoError(t, err)

	for i, wanted := range []string{first, second, confirmed.Txid} {
		clear(chain.loads)
		addr, err := w.GetXpubAddress(desc, i+1, 1, AccountDetailsTxHistoryLight, nil, 0, "")
		require.NoError(t, err)
		require.Equal(t, 3, addr.TotalPages)
		require.Equal(t, 2, addr.UnconfirmedTxs)
		require.Equal(t, "20", addr.UnconfirmedBalanceSat.String())
		require.Len(t, addr.Transactions, 1)
		require.Equal(t, wanted, addr.Transactions[0].Txid)
		wantFirst, wantSecond := 1, 1 // Exact balances scan each pending tx once.
		if i == 0 {
			wantFirst++
		} else if i == 1 {
			wantSecond++
		}
		require.Equal(t, map[string]int{first: wantFirst, second: wantSecond}, chain.loads)
	}
	clear(chain.loads)
	ids, err := w.GetXpubAddress(desc, 1, 1, AccountDetailsTxidHistory, &AddressFilter{Vout: AddressFilterVoutInputs}, 0, "")
	require.NoError(t, err)
	require.Equal(t, []string{first}, ids.Txids)
	require.Equal(t, "20", ids.UnconfirmedBalanceSat.String())
	require.Equal(t, map[string]int{first: 1, second: 1}, chain.loads) // No rich reload.

	for index, expected := range [][]string{{first, second, confirmed.Txid}, {first}, {}} {
		page, err := w.GetXpubAddress(desc, 1, 10, AccountDetailsTxidHistory, &AddressFilter{Vout: index}, 1, "")
		require.NoError(t, err)
		require.ElementsMatch(t, expected, page.Txids)
	}

	// An off-page spend with a missing parent would credit only its change.
	chain.txs[first].Vin[0].Txid = strings.Repeat("44", 32)
	page, err := w.GetXpubAddress(desc, 2, 1, AccountDetailsTxHistoryLight, nil, 0, "")
	require.ErrorIs(t, err, ErrWatchMempoolUnavailable)
	require.Nil(t, page)
	chain.txs[first].Vin[0].Txid = confirmed.Txid

	// An off-page transaction still contributes to the exact pending aggregate.
	// If the lookup is indeterminate, return no aggregate or partial page.
	chain.lookupErrors = map[string]error{second: errors.New("temporary backend failure")}
	for _, detail := range []AccountDetails{AccountDetailsTxHistoryLight, AccountDetailsTxidHistory} {
		addr, err := w.GetXpubAddress(desc, 1, 1, detail, nil, 0, "")
		require.ErrorIs(t, err, ErrWatchMempoolUnavailable)
		require.Nil(t, addr)
	}

	// An explicit missing result is distinct from an indeterminate lookup:
	// a stale mempool index reference must not count as a live pending tx.
	chain.lookupErrors[second] = bchain.ErrTxNotFound
	addr, err := w.GetXpubAddress(desc, 1, 1, AccountDetailsTxHistoryLight, nil, 0, "")
	require.NoError(t, err)
	require.Equal(t, 2, addr.TotalPages)
	require.Equal(t, 1, addr.UnconfirmedTxs)
	require.Equal(t, "-10", addr.UnconfirmedBalanceSat.String())
	require.Len(t, addr.Transactions, 1)
	require.Equal(t, first, addr.Transactions[0].Txid)
	delete(chain.lookupErrors, second)

	// The same explicit missing result on the second pass requires a retry:
	// the balance and ordering were computed with that transaction present.
	clear(chain.loads)
	chain.dropSecondLoad = first
	addr, err = w.GetXpubAddress(desc, 1, 1, AccountDetailsTxHistoryLight, nil, 0, "")
	require.ErrorIs(t, err, ErrWatchMempoolChanged)
	require.Nil(t, addr) // Do not return a misleading shortened page.
}

func TestWatchMempoolHydrationBudget(t *testing.T) {
	sample := &bchain.Tx{Hex: "000102", Vin: []bchain.Vin{{}}, Vout: []bchain.Vout{{}}}
	budget := &watchMempoolHydrationBudget{bytes: 12, edges: 3}
	require.NoError(t, budget.charge(sample))
	require.ErrorIs(t, budget.charge(sample), ErrWatchPageTooLarge)
	require.Equal(t, 6, budget.bytes)
	require.Equal(t, 1, budget.edges)
	budget = &watchMempoolHydrationBudget{bytes: 5, edges: 10}
	require.ErrorIs(t, budget.charge(sample), ErrWatchPageTooLarge)
}
