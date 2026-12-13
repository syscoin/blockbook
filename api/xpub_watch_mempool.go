package api

import (
	"encoding/json"
	"errors"
	"math/big"
	"sort"

	"github.com/golang/glog"
	"github.com/trezor/blockbook/bchain"
)

// Watch-page failures are distinct from invalid descriptors and should be retried.
var (
	ErrWatchMempoolUnavailable = NewAPIError("Watch account mempool unavailable; retry the page", true)
	ErrWatchMempoolChanged     = NewAPIError("Watch account mempool changed; retry the page", true)
)

// Status, filters, and account-wide balances need all matching pending transactions,
// not just the current history page. Keep only txids/timestamps after accumulating
// each transaction, and also bound conversion/prevout work across both passes.
type watchMempoolHydrationBudget struct {
	bytes int
	edges int
}

func newWatchMempoolHydrationBudget() *watchMempoolHydrationBudget {
	return &watchMempoolHydrationBudget{bytes: 32 << 20, edges: 16 << 10}
}

func (b *watchMempoolHydrationBudget) charge(tx *bchain.Tx) error {
	// In the Syscoin adapter the raw RPC JSON is already held by the fetched
	// transaction. Count it as well as the raw hex referenced by the API object.
	raw, _ := tx.CoinSpecificData.(json.RawMessage)
	edges := len(tx.Vin) + len(tx.Vout)
	size := len(tx.Hex) + len(raw)
	if edges > b.edges || size > b.bytes {
		return ErrWatchPageTooLarge
	}
	b.edges -= edges
	b.bytes -= size
	return nil
}

// loadWatchMempoolTx shares the regular conversion semantics, but charges the
// body before materializing rich API records or resolving input prevouts.
func (w *Worker) loadWatchMempoolTx(txid string, budget *watchMempoolHydrationBudget, aliases map[string]struct{}) (*Tx, error) {
	tx, height, err := w.txCache.GetTransaction(txid)
	// Only an explicit missing transaction or a mined transaction can be
	// excluded from the pending totals. In particular a prevout or RPC
	// failure must not be mistaken for eviction.
	if errors.Is(err, bchain.ErrTxNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if tx == nil {
		return nil, errors.New("missing transaction lookup result")
	}
	if tx.Confirmations != 0 {
		return nil, nil
	}
	if err := budget.charge(tx); err != nil {
		return nil, err
	}
	pending, err := w.GetTransactionFromBchainTx(tx, height, false, true, aliases)
	if err != nil {
		return nil, err
	}
	// The general converter permits missing parents. An exact watch balance
	// needs the debit as well as the change, including zero-valued asset inputs.
	for i := range pending.Vin {
		vin := &pending.Vin[i]
		if vin.Coinbase == "" && vin.ValueSat == nil {
			return nil, ErrWatchMempoolUnavailable
		}
	}
	return pending, nil
}

type watchMempoolRef struct {
	addr bchain.AddressDescriptor
	txid xpubTxid
}

func (w *Worker) collectWatchMempool(xd *bchain.XpubDescriptor, data *xpubData, option AccountDetails, filter *AddressFilter,
	inHistory func(*xpubTxid) bool, budget *watchMempoolHydrationBudget, balance *big.Int,
	assets map[string]map[string]*syscoinTokenMempoolInfo) (bchain.MempoolTxidEntries, int, error) {
	outpointBudget := watchMempoolBudget(xd)
	byID := make(map[string][]watchMempoolRef)
	var ids []string
	for _, branch := range data.addresses {
		for i := range branch {
			addr := branch[i].addrDesc
			txids, _, err := w.xpubGetAddressTxids(addr, true, 0, 0, maxInt, nil, outpointBudget)
			if err != nil {
				return nil, 0, err
			}
			for _, txid := range txids {
				if _, exists := byID[txid.txid]; !exists {
					ids = append(ids, txid.txid)
				}
				byID[txid.txid] = append(byID[txid.txid], watchMempoolRef{addr, txid})
			}
		}
	}
	if option == AccountDetailsBasic && filter.AssetsMask == bchain.AllMask {
		return nil, len(ids), nil // Keep the existing inexpensive unique count.
	}

	entries := make(bchain.MempoolTxidEntries, 0, len(ids))
	count := 0
	for _, id := range ids {
		tx, err := w.loadWatchMempoolTx(id, budget, nil)
		if err == ErrWatchPageTooLarge {
			return nil, 0, err
		}
		if err != nil {
			glog.Warning("GetTransaction in watch mempool: ", err)
			return nil, 0, ErrWatchMempoolUnavailable
		}
		if tx == nil {
			continue // Confirmed after the snapshot or explicitly not found.
		}
		if filter.AssetsMask != bchain.AllMask {
			mask := assetMaskFromVersion(w.chainParser, tx.Version)
			if mask != bchain.AllMask && uint32(filter.AssetsMask)&uint32(mask) != uint32(mask) {
				continue
			}
		}
		count++
		add := false
		for _, ref := range byID[id] {
			balance.Add(balance, tx.getAddrVoutValue(ref.addr))
			balance.Sub(balance, tx.getAddrVinValue(ref.addr))
			if option > AccountDetailsBasic {
				addrKey := string(ref.addr)
				perAsset := assets[addrKey]
				if perAsset == nil {
					perAsset = make(map[string]*syscoinTokenMempoolInfo)
					assets[addrKey] = perAsset
				}
				tx.addAddrVoutAssetMempool(ref.addr, perAsset)
				tx.addAddrVinAssetMempool(ref.addr, perAsset)
			}
			add = add || inHistory(&ref.txid)
		}
		if add && option >= AccountDetailsTxidHistory {
			entries = append(entries, bchain.MempoolTxidEntry{Txid: id, Time: uint32(tx.Blocktime)})
		}
	}
	sort.Sort(entries) // Descending timestamp, then descending txid, as regular xpubs.
	return entries, count, nil
}
