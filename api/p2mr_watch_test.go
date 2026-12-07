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
}
