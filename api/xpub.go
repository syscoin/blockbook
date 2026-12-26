package api

import (
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/juju/errors"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/common"
	"github.com/trezor/blockbook/db"
)

var ErrWatchPageTooLarge = NewAPIError("Watch page exceeds the account scan limit; request fewer roots or query the address directly", true)

const watchBalanceBytes = 4 << 20
const watchHistoryBytes = 16 << 20
const watchAssetCount = 16384
const watchHistoryCount = 100000
const watchMempoolOutpoints = 4096

func watchMempoolBudget(xd *bchain.XpubDescriptor) *bchain.MempoolOutpointBudget {
	if xd.Windows == nil {
		return nil
	}
	return &bchain.MempoolOutpointBudget{Remaining: watchMempoolOutpoints}
}

const txInput = 1
const txOutput = 2

// XpubConfig is the resolved xpub configuration for a single Worker instance.
type XpubConfig struct {
	MaxCacheExpirationSeconds int
	MaxCacheEntries           int
	MaxCacheBytes             int
	DefaultAddressesGap       int
	MaxAddressesGap           int
	MaxAddressDerivations     int // computed: (MaxAddressesGap + 1) * 2
}

// DefaultXpubConfig returns the built-in defaults for xpub expansion and
// caching. Operators can override these per-coin via
// `additional_params.xpubConfig` in `configs/coins/*.json`.
func DefaultXpubConfig() XpubConfig {
	return finalizeXpubConfig(XpubConfig{
		MaxCacheExpirationSeconds: 3600,
		MaxCacheEntries:           5000,
		MaxCacheBytes:             1 << 30,
		DefaultAddressesGap:       20,
		MaxAddressesGap:           10000,
	})
}

// finalizeXpubConfig computes MaxAddressDerivations from MaxAddressesGap and clamps DefaultAddressesGap to not exceed
// MaxAddressesGap; every path producing an XpubConfig must run through it.
func finalizeXpubConfig(cfg XpubConfig) XpubConfig {
	if cfg.DefaultAddressesGap > cfg.MaxAddressesGap {
		cfg.DefaultAddressesGap = cfg.MaxAddressesGap
	}
	cfg.MaxAddressDerivations = (cfg.MaxAddressesGap + 1) * 2
	return cfg
}

// ApplyXpubConfig overlays the optional per-coin override onto the built-in
// defaults. Zero / missing wire fields keep the default; explicitly set but
// invalid values (negative) keep the default and log a warning.
func ApplyXpubConfig(o *bchain.XpubConfig) XpubConfig {
	cfg := DefaultXpubConfig()
	if o == nil {
		return cfg
	}
	apply := func(field string, v int, set func(int)) {
		if v <= 0 {
			if v < 0 {
				glog.Warningf("xpub: xpubConfig.%s=%d is invalid, keeping default", field, v)
			}
			return
		}
		set(v)
	}
	apply("maxCacheExpirationSeconds", o.MaxCacheExpirationSeconds, func(v int) { cfg.MaxCacheExpirationSeconds = v })
	apply("maxCacheEntries", o.MaxCacheEntries, func(v int) { cfg.MaxCacheEntries = v })
	apply("maxCacheBytes", o.MaxCacheBytes, func(v int) { cfg.MaxCacheBytes = v })
	apply("defaultAddressesGap", o.DefaultAddressesGap, func(v int) { cfg.DefaultAddressesGap = v })
	apply("maxAddressesGap", o.MaxAddressesGap, func(v int) { cfg.MaxAddressesGap = v })
	return finalizeXpubConfig(cfg)
}

var cachedXpubs map[string]xpubData
var cachedXpubsMux sync.Mutex

const xpubLogPrefix = 30

type xpubTxid struct {
	txid        string
	height      uint32
	inputOutput byte
	// Keep the common single index inline. Only repeated destinations or
	// multiple inputs at the same address need additional index storage.
	position   int32
	additional []int32
}

func (tx *xpubTxid) addIndex(index int32) {
	first := tx.inputOutput == 0
	if index < 0 {
		tx.inputOutput |= txInput
		index = ^index
	} else {
		tx.inputOutput |= txOutput
	}
	if first {
		tx.position = index
	} else if index != tx.position {
		tx.additional = append(tx.additional, index)
	}
}

func (tx *xpubTxid) matchesIndex(filter int) bool {
	switch filter {
	case AddressFilterVoutOff:
		return true
	case AddressFilterVoutInputs:
		return tx.inputOutput&txInput != 0
	case AddressFilterVoutOutputs:
		return tx.inputOutput&txOutput != 0
	}
	if tx.inputOutput != 0 && int(tx.position) == filter {
		return true
	}
	for _, index := range tx.additional {
		if int(index) == filter {
			return true
		}
	}
	return false
}

type xpubTxids []xpubTxid

func (a xpubTxids) Len() int      { return len(a) }
func (a xpubTxids) Swap(i, j int) { a[i], a[j] = a[j], a[i] }
func (a xpubTxids) Less(i, j int) bool {
	// if the heights are equal, make inputs less than outputs
	hi := a[i].height
	hj := a[j].height
	if hi == hj {
		return (a[i].inputOutput & txInput) >= (a[j].inputOutput & txInput)
	}
	return hi > hj
}

type xpubAddress struct {
	addrDesc  bchain.AddressDescriptor
	balance   *db.AddrBalance
	txs       uint32
	maxHeight uint32
	complete  bool
	txids     xpubTxids
}

type xpubData struct {
	descriptor      *bchain.XpubDescriptor
	gap             int
	accessed        int64
	basePath        string
	dataHeight      uint32
	dataHash        string
	txCountEstimate uint32
	sentSat         big.Int
	balanceSat      big.Int
	mergedTxids     xpubTxids
	addresses       [][]xpubAddress
	// bytes is the estimate charged to cachedXpubsBytes for this entry, kept so
	// eviction can credit exactly what insertion debited
	bytes int
}

var cachedXpubsBytes int64

// SYSCOIN: include the slice header for extra positions in both copies of
// an entry. The underlying positions are shared and charged once per address.
const (
	xpubCacheEntryOverheadBytes = 256
	xpubCacheAddressBytes       = 96
	xpubCacheBalanceBytes       = 144
	xpubCacheUtxoBytes          = 112
	xpubCacheTxidBytes          = 128
	xpubCacheMergedTxidBytes    = 56
)

// xpubDataEstimatedBytes approximates the heap held by one cache entry; txids
// dominate because every one is a separate 64-byte string.
func xpubDataEstimatedBytes(data *xpubData, keyLen int) int {
	size := xpubCacheEntryOverheadBytes + keyLen + len(data.mergedTxids)*xpubCacheMergedTxidBytes
	for _, da := range data.addresses {
		size += len(da) * xpubCacheAddressBytes
		for i := range da {
			ad := &da[i]
			size += len(ad.txids) * xpubCacheTxidBytes
			for j := range ad.txids {
				size += 4 * cap(ad.txids[j].additional)
			}
			if ad.balance != nil {
				size += xpubCacheBalanceBytes + len(ad.balance.Utxos)*xpubCacheUtxoBytes + len(ad.balance.AssetBalances)*192
			}
		}
	}
	return size
}

// deleteCachedXpubLocked removes an entry and credits its bytes; the only way
// entries may leave the map so the byte total cannot drift.
func deleteCachedXpubLocked(key string) {
	if data, ok := cachedXpubs[key]; ok {
		cachedXpubsBytes -= int64(data.bytes)
		delete(cachedXpubs, key)
	}
}

// putCachedXpubLocked is the only way entries enter the map; it charges the
// estimate that deleteCachedXpubLocked later credits.
func putCachedXpubLocked(key string, data *xpubData) {
	deleteCachedXpubLocked(key)
	data.bytes = xpubDataEstimatedBytes(data, len(key))
	cachedXpubs[key] = *data
	cachedXpubsBytes += int64(data.bytes)
}

func (w *Worker) setXpubCacheMetricsLocked() {
	w.metrics.XPubCacheSize.Set(float64(len(cachedXpubs)))
	w.metrics.XPubCacheBytes.Set(float64(cachedXpubsBytes))
}

func (w *Worker) initXpubCache() {
	cachedXpubsMux.Lock()
	if cachedXpubs == nil {
		cachedXpubs = make(map[string]xpubData)
		go func() {
			for {
				time.Sleep(20 * time.Second)
				w.evictXpubCacheItems()
			}
		}()
	}
	cachedXpubsMux.Unlock()
}

func (w *Worker) evictXpubCacheItems() {
	now := time.Now().Unix()
	cachedXpubsMux.Lock()
	count := evictXpubCacheItemsLocked(now, int64(w.xpubConfig.MaxCacheExpirationSeconds), w.xpubConfig.MaxCacheEntries, int64(w.xpubConfig.MaxCacheBytes))
	cacheSize := len(cachedXpubs)
	cacheBytes := cachedXpubsBytes
	w.setXpubCacheMetricsLocked()
	cachedXpubsMux.Unlock()

	glog.Info("Evicted ", count, " items from xpub cache, cache size ", cacheSize, ", ~", cacheBytes>>20, " MB")
}

func evictXpubCacheItemsLocked(now int64, expirationSeconds int64, maxEntries int, maxBytes int64) int {
	threshold := now - expirationSeconds
	count := 0
	for k, v := range cachedXpubs {
		if v.accessed < threshold {
			deleteCachedXpubLocked(k)
			count++
		}
	}
	return count + trimXpubCacheItemsLocked(maxEntries, maxBytes)
}

// trimXpubCacheItemsLocked evicts the least recently accessed entries until
// both caps hold; the byte cap bounds memory, since one entry's txid history is
// unbounded. An entry larger than maxBytes evicts itself too.
func trimXpubCacheItemsLocked(maxEntries int, maxBytes int64) int {
	over := func() bool {
		return len(cachedXpubs) > maxEntries || (len(cachedXpubs) > 0 && cachedXpubsBytes > maxBytes)
	}
	if !over() {
		return 0
	}
	// an insert usually overshoots by one entry, where a linear scan beats sorting
	type keyAccess struct {
		key      string
		accessed int64
	}
	var oldest keyAccess
	found := false
	for k, v := range cachedXpubs {
		if !found || v.accessed < oldest.accessed || (v.accessed == oldest.accessed && k < oldest.key) {
			oldest, found = keyAccess{k, v.accessed}, true
		}
	}
	deleteCachedXpubLocked(oldest.key)
	count := 1
	if !over() {
		return count
	}
	// a large entry can displace thousands; sort once instead of rescanning per eviction
	lru := make([]keyAccess, 0, len(cachedXpubs))
	for k, v := range cachedXpubs {
		lru = append(lru, keyAccess{k, v.accessed})
	}
	sort.Slice(lru, func(i, j int) bool {
		return lru[i].accessed < lru[j].accessed || (lru[i].accessed == lru[j].accessed && lru[i].key < lru[j].key)
	})
	for _, e := range lru {
		if !over() {
			break
		}
		deleteCachedXpubLocked(e.key)
		count++
	}
	return count
}

func validateXpubScanLimits(xd *bchain.XpubDescriptor, gap int, maxDerivations int) error {
	if len(xd.ChangeIndexes) > bchain.MaxXpubChangeIndexes {
		return errors.Errorf("Xpub descriptor change index count %d exceeds limit %d", len(xd.ChangeIndexes), bchain.MaxXpubChangeIndexes)
	}
	derivations := len(xd.ChangeIndexes) * gap
	if xd.Windows != nil {
		derivations = 0
		for _, window := range xd.Windows {
			derivations += len(window.Scripts)
		}
	}
	if derivations > maxDerivations {
		return errors.Errorf("Xpub descriptor scan size %d exceeds limit %d", derivations, maxDerivations)
	}
	return nil
}

func (w *Worker) xpubGetAddressTxids(addrDesc bchain.AddressDescriptor, mempool bool, fromHeight, toHeight uint32, maxResults int, budget *db.ScanBudget, mempoolBudget *bchain.MempoolOutpointBudget) ([]xpubTxid, bool, error) {
	var err error
	complete := true
	txs := make([]xpubTxid, 0, 4)
	var callback db.GetTransactionsCallback
	callback = func(txid string, height uint32, indexes []int32) error {
		// take all txs in the last found block even if it exceeds maxResults
		if len(txs) >= maxResults && txs[len(txs)-1].height != height {
			complete = false
			return &db.StopIteration{}
		}
		item := xpubTxid{txid: txid, height: height}
		for _, index := range indexes {
			item.addIndex(index)
		}
		txs = append(txs, item)
		return nil
	}
	if mempool {
		uniqueTxs := make(map[string]int)
		o, err := w.getMempoolOutpoints(addrDesc, mempoolBudget)
		if err != nil {
			return nil, false, err
		}
		for _, m := range o {
			if l, found := uniqueTxs[m.Txid]; !found {
				l = len(txs)
				callback(m.Txid, 0, []int32{m.Vout})
				if len(txs) > l {
					uniqueTxs[m.Txid] = l
				}
			} else {
				txs[l].addIndex(m.Vout)
			}
		}
	} else {
		err = w.db.GetAddrDescTransactionsBudget(addrDesc, fromHeight, toHeight, callback, budget)
		if err != nil {
			return nil, false, err
		}
	}
	return txs, complete, nil
}

// SYSCOIN: An asset mask also prevents use of the unfiltered transaction cache.
func isUnfilteredXpubTxidFilter(filter *AddressFilter) bool {
	return filter == nil || filter.FromHeight == 0 && filter.ToHeight == 0 && filter.Vout == AddressFilterVoutOff && filter.AssetsMask == bchain.AllMask
}

func mergeXpubTxids(data *xpubData) xpubTxids {
	txcMap := make(map[string]struct{}, data.txCountEstimate)
	txc := make(xpubTxids, 0, data.txCountEstimate)
	for _, da := range data.addresses {
		for i := range da {
			for _, txid := range da[i].txids {
				if _, foundTx := txcMap[txid.txid]; foundTx {
					continue
				}
				txcMap[txid.txid] = struct{}{}
				txc = append(txc, txid)
			}
		}
	}
	sort.Stable(txc)
	return txc
}

func (w *Worker) xpubCheckAndLoadTxids(ad *xpubAddress, maxHeight uint32, budget *db.ScanBudget) (bool, error) {
	// skip if not used
	if ad.balance == nil {
		return false, nil
	}
	// if completely loaded, check if there are not some new txs and load if necessary
	if ad.complete {
		if ad.balance.Txs != ad.txs {
			newTxids, _, err := w.xpubGetAddressTxids(ad.addrDesc, false, ad.maxHeight+1, maxHeight, maxInt, budget, nil)
			if err == nil {
				ad.txids = append(newTxids, ad.txids...)
				ad.maxHeight = maxHeight
				ad.txs = uint32(len(ad.txids))
				if ad.txs != ad.balance.Txs {
					glog.Warning("xpubCheckAndLoadTxids inconsistency ", ad.addrDesc, ", ad.txs=", ad.txs, ", ad.balance.Txs=", ad.balance.Txs)
				}
			}
			return err == nil, err
		}
		return false, nil
	}
	// load all txids to get paging correctly
	newTxids, complete, err := w.xpubGetAddressTxids(ad.addrDesc, false, 0, maxHeight, maxInt, budget, nil)
	if err != nil {
		return false, err
	}
	ad.txids = newTxids
	ad.complete = complete
	ad.maxHeight = maxHeight
	if complete {
		ad.txs = uint32(len(ad.txids))
		if ad.txs != ad.balance.Txs {
			glog.Warning("xpubCheckAndLoadTxids inconsistency ", ad.addrDesc, ", ad.txs=", ad.txs, ", ad.balance.Txs=", ad.balance.Txs)
		}
	}
	return true, nil
}

func (w *Worker) xpubDerivedAddressBalance(data *xpubData, ad *xpubAddress, budget *db.ScanBudget, detail db.AddressBalanceDetail) (bool, error) {
	var err error
	if ad.balance, err = w.db.GetAddrDescBalanceBudget(ad.addrDesc, detail, budget); err != nil {
		return false, err
	}
	if ad.balance != nil {
		if budget != nil && uint64(data.txCountEstimate)+uint64(ad.balance.Txs) > 1<<32-1 {
			return false, ErrWatchPageTooLarge
		}
		data.txCountEstimate += ad.balance.Txs
		data.sentSat.Add(&data.sentSat, &ad.balance.SentSat)
		data.balanceSat.Add(&data.balanceSat, &ad.balance.BalanceSat)
		return true, nil
	}
	return false, nil
}

func (w *Worker) xpubScanAddresses(xd *bchain.XpubDescriptor, data *xpubData, addresses []xpubAddress, gap int, change uint32, minDerivedIndex int, fork bool, derivedBefore int, maxDerivations int, budget *db.ScanBudget, detail db.AddressBalanceDetail) (int, []xpubAddress, error) {
	if total := derivedBefore + len(addresses); total > maxDerivations {
		return 0, nil, errors.Errorf("Xpub descriptor scan size %d exceeds limit %d", total, maxDerivations)
	}
	// rescan known addresses
	lastUsed := 0
	for i := range addresses {
		ad := &addresses[i]
		if fork {
			// reset the cached data
			ad.txs = 0
			ad.maxHeight = 0
			ad.complete = false
			ad.txids = nil
		}
		used, err := w.xpubDerivedAddressBalance(data, ad, budget, detail)
		if err != nil {
			return 0, nil, err
		}
		if used {
			lastUsed = i
		}
	}
	// derive new addresses as necessary
	for {
		from := len(addresses)
		var to int
		if xd.Windows != nil {
			to = len(xd.Windows[change].Scripts)
			if from >= to {
				break
			}
		} else {
			missing := from - lastUsed
			if missing >= gap {
				break
			}
			to = from + gap - missing
			if to < minDerivedIndex {
				to = minDerivedIndex
			}
		}
		if total := derivedBefore + to; total > maxDerivations {
			return 0, nil, errors.Errorf("Xpub descriptor scan size %d exceeds limit %d", total, maxDerivations)
		}
		descriptors, err := w.chainParser.DeriveAddressDescriptorsFromTo(xd, change, uint32(from), uint32(to))
		if err != nil {
			return 0, nil, err
		}
		for i, a := range descriptors {
			ad := xpubAddress{addrDesc: a}
			used, err := w.xpubDerivedAddressBalance(data, &ad, budget, detail)
			if err != nil {
				return 0, nil, err
			}
			if used {
				lastUsed = i + from
			}
			addresses = append(addresses, ad)
		}
	}
	return lastUsed, addresses, nil
}

func (w *Worker) tokenFromXpubAddress(data *xpubData, ad *xpubAddress, changeIndex int, index int, option AccountDetails) Token {
	a, _, _ := w.chainParser.GetAddressesFromAddrDesc(ad.addrDesc)
	var address string
	if len(a) > 0 {
		address = a[0]
	}
	var balance, totalReceived, totalSent *big.Int
	var transfers int
	if ad.balance != nil {
		transfers = int(ad.balance.Txs)
		if option >= AccountDetailsTokenBalances {
			balance = &ad.balance.BalanceSat
			totalSent = &ad.balance.SentSat
			totalReceived = ad.balance.ReceivedSat()
		}
	}
	return Token{
		// Deprecated: Use Standard instead.
		Type:             bchain.XPUBAddressStandard,
		Standard:         bchain.XPUBAddressStandard,
		Name:             address,
		Decimals:         w.chainParser.AmountDecimals(),
		BalanceSat:       (*Amount)(balance),
		TotalReceivedSat: (*Amount)(totalReceived),
		TotalSentSat:     (*Amount)(totalSent),
		Transfers:        transfers,
		Path:             fmt.Sprintf("%s/%d/%d", data.basePath, changeIndex, index),
	}
}

// SYSCOIN: assetTokensFromXpubAddress returns SPT balances grouped by derived
// XPUB address. The base SYS address token remains handled by tokenFromXpubAddress.
func (w *Worker) assetTokensFromXpubAddress(data *xpubData, ad *xpubAddress, changeIndex int, index int, option AccountDetails, mempool map[string]*syscoinTokenMempoolInfo) ([]Token, int, error) {
	if option < AccountDetailsTokenBalances {
		return nil, 0, nil
	}
	a, _, _ := w.chainParser.GetAddressesFromAddrDesc(ad.addrDesc)
	var address string
	if len(a) > 0 {
		address = a[0]
	}
	var balances map[uint64]*bchain.AssetBalance
	if ad.balance != nil {
		balances = ad.balance.AssetBalances
	}
	tokens, count, err := w.getSyscoinAddressAssetTokens(address, balances, mempool)
	if err != nil {
		return nil, 0, err
	}
	path := fmt.Sprintf("%s/%d/%d", data.basePath, changeIndex, index)
	for i := range tokens {
		tokens[i].Path = path
	}
	sort.Sort(Tokens(tokens))
	return tokens, count, nil
}

// returns true if addresses are "own", i.e. the address belongs to the xpub
func isOwnAddresses(xpubAddresses map[string]struct{}, addresses []string) bool {
	if len(addresses) == 1 {
		_, found := xpubAddresses[addresses[0]]
		return found
	}
	return false
}

func setIsOwnAddresses(txs []*Tx, xpubAddresses map[string]struct{}) {
	for i := range txs {
		tx := txs[i]
		for j := range tx.Vin {
			vin := &tx.Vin[j]
			if isOwnAddresses(xpubAddresses, vin.Addresses) {
				vin.IsOwn = true
			}
		}
		for j := range tx.Vout {
			vout := &tx.Vout[j]
			if isOwnAddresses(xpubAddresses, vout.Addresses) {
				vout.IsOwn = true
			}
		}
	}
}

// getXpubDataCached returns the published snapshot without taking the
// per-descriptor lock when the request cannot mutate it: same tip, same gap,
// nothing to load. Keeps warm reads of a hot descriptor parallel.
func (w *Worker) getXpubDataCached(key string, option AccountDetails, filter *AddressFilter, gap int) (*xpubData, uint32, bool) {
	cachedXpubsMux.Lock()
	data, inCache := cachedXpubs[key]
	cachedXpubsMux.Unlock()
	if !inCache || data.gap != gap {
		return nil, 0, false
	}
	bestheight, besthash, err := w.db.GetBestBlock()
	if err != nil || besthash != data.dataHash {
		return nil, 0, false
	}
	if option >= AccountDetailsTxidHistory {
		if xpubTxidLoadNeeded(&data) {
			return nil, 0, false
		}
		if data.mergedTxids == nil && isUnfilteredXpubTxidFilter(filter) {
			return nil, 0, false
		}
	}
	// bump accessed so the evictor does not drop a hot entry served fast-path only
	now := time.Now().Unix()
	cachedXpubsMux.Lock()
	if current, ok := cachedXpubs[key]; ok {
		current.accessed = now
		cachedXpubs[key] = current
	}
	cachedXpubsMux.Unlock()
	return &data, bestheight, true
}

func (w *Worker) getXpubData(xd *bchain.XpubDescriptor, page int, txsOnPage int, option AccountDetails, filter *AddressFilter, gap int) (*xpubData, uint32, bool, error) {
	return w.getXpubDataWithDetail(xd, option, filter, gap, false)
}
func (w *Worker) getXpubDataWithDetail(xd *bchain.XpubDescriptor, option AccountDetails, filter *AddressFilter, gap int, utxos bool) (*xpubData, uint32, bool, error) {
	if w.chainType != bchain.ChainBitcoinType {
		return nil, 0, false, ErrUnsupportedXpub
	}
	var (
		err        error
		bestheight uint32
		besthash   string
	)
	if gap <= 0 {
		gap = w.xpubConfig.DefaultAddressesGap
	} else if gap > w.xpubConfig.MaxAddressesGap {
		// limit the maximum gap to protect against unreasonably big values that could cause high load of the server
		gap = w.xpubConfig.MaxAddressesGap
	}
	// gap is increased one as there must be gap of empty addresses before the derivation is stopped
	gap++
	if err := validateXpubScanLimits(xd, gap, w.xpubConfig.MaxAddressDerivations); err != nil {
		return nil, 0, false, err
	}
	key := xd.XpubDescriptor
	detail := db.AddressBalanceDetail(db.AddressBalanceDetailUTXO)
	var balanceBudget, historyBudget *db.ScanBudget
	if xd.Windows != nil {
		gap = 0
		key = xd.ScanKey
		if utxos {
			key += ":utxo"
		} else {
			detail = db.AddressBalanceDetailNoUTXO
		}
		balanceBudget = &db.ScanBudget{Bytes: watchBalanceBytes, Assets: watchAssetCount, Err: ErrWatchPageTooLarge}
		historyBudget = &db.ScanBudget{Bytes: watchHistoryBytes, Err: ErrWatchPageTooLarge}
	}
	if data, bestheight, ok := w.getXpubDataCached(key, option, filter, gap); ok {
		w.metrics.XPubCacheHits.Inc()
		return data, bestheight, true, nil
	}
	// Serialize updates for this descriptor; the expensive per-tx response
	// building in the caller runs after this returns and stays concurrent.
	mu := xpubUpdateLock(key)
	mu.Lock()
	defer mu.Unlock()
	var processedHash string
	cachedXpubsMux.Lock()
	data, inCache := cachedXpubs[key]
	cachedXpubsMux.Unlock()
	owned := !inCache // whether data.addresses is a private copy safe to mutate
	// absent = derived from scratch, gap = cached under another gap and re-derived,
	// stale = every address rescanned after a new block, history = txids loaded from the db
	missReason := ""
	if !inCache {
		missReason = "absent"
	} else if data.gap != gap {
		missReason = "gap"
	}
	// to load all data for xpub may take some time, do it in a loop to process a possible new block
	for {
		bestheight, besthash, err = w.db.GetBestBlock()
		if err != nil {
			return nil, 0, inCache, errors.Annotatef(err, "GetBestBlock")
		}
		if besthash == processedHash {
			break
		}
		fork := false
		if !inCache || data.gap != gap {
			data = xpubData{
				gap:       gap,
				addresses: make([][]xpubAddress, len(xd.ChangeIndexes)),
			}
			data.basePath, err = w.chainParser.DerivationBasePath(xd)
			if err != nil {
				return nil, 0, inCache, err
			}
			owned = true
		} else {
			hash, err := w.db.GetBlockHash(data.dataHeight)
			if err != nil {
				return nil, 0, inCache, err
			}
			if hash != data.dataHash {
				// in case of for reset all cached data
				fork = true
			}
		}
		processedHash = besthash
		needsRescan := data.dataHeight < bestheight || fork
		// Copy-on-write before any mutation so a concurrent reader holding the
		// previously published snapshot never has its arrays changed underneath.
		if !owned && (needsRescan || (option >= AccountDetailsTxidHistory && xpubTxidLoadNeeded(&data))) {
			data.addresses = cloneXpubAddresses(data.addresses)
			owned = true
		}
		if needsRescan {
			if missReason == "" {
				missReason = "stale"
			}
			data.dataHeight = bestheight
			data.dataHash = besthash
			data.balanceSat = *new(big.Int)
			data.sentSat = *new(big.Int)
			data.txCountEstimate = 0
			data.mergedTxids = nil
			var minDerivedIndex int
			totalDerived := 0
			for i, change := range xd.ChangeIndexes {
				minDerivedIndex, data.addresses[i], err = w.xpubScanAddresses(xd, &data, data.addresses[i], gap, change, minDerivedIndex, fork, totalDerived, w.xpubConfig.MaxAddressDerivations, balanceBudget, detail)
				if err != nil {
					return nil, 0, inCache, err
				}
				totalDerived += len(data.addresses[i])
			}
		}
		if option >= AccountDetailsTxidHistory {
			if historyBudget != nil && data.txCountEstimate > watchHistoryCount {
				return nil, 0, inCache, ErrWatchPageTooLarge
			}
			txidsChanged := false
			for _, da := range data.addresses {
				for i := range da {
					changed := false
					if changed, err = w.xpubCheckAndLoadTxids(&da[i], bestheight, historyBudget); err != nil {
						return nil, 0, inCache, err
					}
					txidsChanged = txidsChanged || changed
				}
			}
			if txidsChanged {
				data.mergedTxids = nil
				if missReason == "" {
					missReason = "history"
				}
			}
			if isUnfilteredXpubTxidFilter(filter) && data.mergedTxids == nil {
				data.mergedTxids = mergeXpubTxids(&data)
			}
		}
	}
	data.accessed = time.Now().Unix()
	cachedXpubsMux.Lock()
	if cachedXpubs == nil {
		cachedXpubs = make(map[string]xpubData)
	}
	// Serving a bounded but uncacheable window should not evict smaller, reusable accounts.
	if xd.Windows == nil || w.xpubConfig.MaxCacheBytes <= 0 || xpubDataEstimatedBytes(&data, len(key)) <= w.xpubConfig.MaxCacheBytes {
		putCachedXpubLocked(key, &data)
	} else {
		deleteCachedXpubLocked(key)
	}
	trimXpubCacheItemsLocked(w.xpubConfig.MaxCacheEntries, int64(w.xpubConfig.MaxCacheBytes))
	w.setXpubCacheMetricsLocked()
	cachedXpubsMux.Unlock()
	if missReason != "" {
		w.metrics.XPubCacheMisses.With(common.Labels{"reason": missReason}).Inc()
	} else {
		w.metrics.XPubCacheHits.Inc()
	}
	return &data, bestheight, inCache, nil
}

// xpubParseError classifies a rejected xpub for GetXpubAddress: a malformed key is caller input
// and must surface as a public 400, not as a logged 500. Only GetXpubAddress uses it; the utxo and
// balance-history callers rely on a non-public error to fall back to the plain-address path.
func (w *Worker) xpubParseError(err error) error {
	if w.chainType != bchain.ChainBitcoinType {
		return ErrUnsupportedXpub
	}
	return NewAPIError(fmt.Sprintf("Invalid xpub, %v", err), true)
}

// GetXpubAddress computes address value and gets transactions for given address
func (w *Worker) GetXpubAddress(xpub string, page int, txsOnPage int, option AccountDetails, filter *AddressFilter, gap int, secondaryCoin string) (*Address, error) {
	start := time.Now()
	page--
	if page < 0 {
		page = 0
	}
	if filter == nil {
		// SYSCOIN: An omitted filter includes every asset transaction type.
		filter = &AddressFilter{Vout: AddressFilterVoutOff, AssetsMask: bchain.AllMask}
	}
	var (
		txc            xpubTxids
		txmMap         map[string]*Tx
		txCount        int
		txs            []*Tx
		txids          []string
		pg             Paging
		mempoolEntries bchain.MempoolTxidEntries
		filtered       bool
		uBalSat        big.Int
		unconfirmedTxs int
	)
	xd, err := w.chainParser.ParseXpub(xpub)
	if err != nil {
		return nil, w.xpubParseError(err)
	}
	data, bestheight, inCache, err := w.getXpubData(xd, page, txsOnPage, option, filter, gap)
	if err != nil {
		return nil, err
	}
	accountAddrDescs := make(map[string]struct{}) // SYSCOIN
	for _, da := range data.addresses {
		for i := range da {
			accountAddrDescs[string(da[i].addrDesc)] = struct{}{}
		}
	}
	// SYSCOIN: Asset masks participate in confirmed transaction filtering.
	var txidFilter func(txid *xpubTxid, ad *xpubAddress) bool
	if !(filter.FromHeight == 0 && filter.ToHeight == 0 && filter.Vout == AddressFilterVoutOff && filter.AssetsMask == bchain.AllMask) {
		toHeight := maxUint32
		if filter.ToHeight != 0 {
			toHeight = filter.ToHeight
		}
		txidFilter = func(txid *xpubTxid, ad *xpubAddress) bool {
			if txid.height < filter.FromHeight || txid.height > toHeight {
				return false
			}
			if !txid.matchesIndex(filter.Vout) {
				return false
			}
			// SYSCOIN: Match asset transaction types from the indexed version.
			if filter.AssetsMask != bchain.AllMask {
				ta, err := w.db.GetTxAddresses(txid.txid)
				if err != nil || ta == nil {
					glog.Warningf("GetTxAddresses xpub assetMask filter %v: %v", txid.txid, err)
					return false
				}
				mask := assetMaskFromVersion(w.chainParser, ta.Version)
				if mask != bchain.AllMask && uint32(filter.AssetsMask)&uint32(mask) != uint32(mask) {
					return false
				}
			}
			return true
		}
		filtered = true
	}
	// SYSCOIN: Apply mempool filters independently of confirmed transaction metadata.
	xpubMempoolTxidFilter := func(txid *xpubTxid) bool {
		if filter.FromHeight != 0 {
			return false
		}
		return txid.matchesIndex(filter.Vout)
	}
	addresses := w.newAddressesMapForAliases()
	xpubAssetMempool := make(map[string]map[string]*syscoinTokenMempoolInfo) // SYSCOIN
	// process mempool, only if ToHeight is not specified
	var watchBudget *watchMempoolHydrationBudget
	if filter.ToHeight == 0 && !filter.OnlyConfirmed && xd.Windows != nil {
		watchBudget = newWatchMempoolHydrationBudget()
		mempoolEntries, unconfirmedTxs, err = w.collectWatchMempool(xd, data, option, filter, xpubMempoolTxidFilter, watchBudget, &uBalSat, xpubAssetMempool)
		if err != nil {
			return nil, err
		}
	} else if filter.ToHeight == 0 && !filter.OnlyConfirmed {
		txmMap = make(map[string]*Tx)
		// SYSCOIN: Count transactions once while retaining per-address balance updates.
		countedMempoolTxs := make(map[string]struct{})
		addedMempoolEntries := make(map[string]struct{})
		mempoolEntries = make(bchain.MempoolTxidEntries, 0)
		for _, da := range data.addresses {
			for i := range da {
				ad := &da[i]
				newTxids, _, err := w.xpubGetAddressTxids(ad.addrDesc, true, 0, 0, maxInt, nil, nil)
				if err != nil {
					return nil, err
				}
				for _, txid := range newTxids {
					// the same tx can have multiple addresses from the same xpub, get it from backend it only once
					tx, foundTx := txmMap[txid.txid]
					// SYSCOIN: Asset filtering needs the transaction version even for basic detail.
					needTx := option != AccountDetailsBasic || filter.AssetsMask != bchain.AllMask
					if option == AccountDetailsBasic && !needTx {
						// Basic detail: skip per-tx loading. Count unique mempool txids
						// across derived addresses; the count may transiently include
						// entries that have just been confirmed but not yet evicted.
						if _, counted := countedMempoolTxs[txid.txid]; !counted {
							txmMap[txid.txid] = nil
							countedMempoolTxs[txid.txid] = struct{}{}
							unconfirmedTxs++
						}
						continue
					}
					if !foundTx || tx == nil {
						tx, err = w.getTransaction(txid.txid, false, true, addresses)
						// mempool transaction may fail
						if err != nil || tx == nil {
							glog.Warning("GetTransaction in mempool: ", err)
							continue
						}
						txmMap[txid.txid] = tx
					}
					// skip already confirmed txs, mempool may be out of sync
					if tx.Confirmations == 0 {
						// SYSCOIN: Exclude mempool transactions outside the requested asset mask.
						if filter.AssetsMask != bchain.AllMask {
							mask := assetMaskFromVersion(w.chainParser, tx.Version)
							if mask != bchain.AllMask && uint32(filter.AssetsMask)&uint32(mask) != uint32(mask) {
								continue
							}
						}
						if _, counted := countedMempoolTxs[txid.txid]; !counted {
							countedMempoolTxs[txid.txid] = struct{}{}
							unconfirmedTxs++
						}
						uBalSat.Add(&uBalSat, tx.getAddrVoutValue(ad.addrDesc))
						uBalSat.Sub(&uBalSat, tx.getAddrVinValue(ad.addrDesc))
						// SYSCOIN: Accumulate SPT mempool balances for each derived address.
						if option > AccountDetailsBasic {
							addrKey := string(ad.addrDesc)
							assetMempool := xpubAssetMempool[addrKey]
							if assetMempool == nil {
								assetMempool = make(map[string]*syscoinTokenMempoolInfo)
								xpubAssetMempool[addrKey] = assetMempool
							}
							tx.addAddrVoutAssetMempool(ad.addrDesc, assetMempool)
							tx.addAddrVinAssetMempool(ad.addrDesc, assetMempool)
						}
						// SYSCOIN: Mempool txs enter the paged sequence once, uniquely and filtered.
						if xpubMempoolTxidFilter(&txid) {
							if _, added := addedMempoolEntries[txid.txid]; added {
								continue
							}
							addedMempoolEntries[txid.txid] = struct{}{}
							mempoolEntries = append(mempoolEntries, bchain.MempoolTxidEntry{Txid: txid.txid, Time: uint32(tx.Blocktime)})
						}
					}
				}
			}
		}
		// sort the entries by time descending
		sort.Sort(mempoolEntries)
	}
	if option >= AccountDetailsTxidHistory {
		if txidFilter == nil {
			// Shared with xpubData cache; do not mutate in this request path.
			txc = data.mergedTxids
			if txc == nil {
				txc = mergeXpubTxids(data)
			}
			txCount = len(txc)
		} else {
			txcMap := make(map[string]bool)
			txc = make(xpubTxids, 0, 32)
			for _, da := range data.addresses {
				for i := range da {
					ad := &da[i]
					for _, txid := range ad.txids {
						added := txcMap[txid.txid]
						// add tx only once
						if !added {
							add := txidFilter(&txid, ad)
							txcMap[txid.txid] = add
							if add {
								txc = append(txc, txid)
							}
						}
					}
				}
			}
			sort.Stable(txc)
			txCount = len(txcMap)
		}
		var from, to, mempoolFrom, mempoolTo int
		pg, mempoolFrom, mempoolTo, from, to, page = computeAccountPaging(len(mempoolEntries), len(txc), page, txsOnPage)
		// filtered txc is not the whole history, so an exact TotalPages cannot be computed
		if filtered && len(txc) >= txsOnPage {
			pg.TotalPages = -1
		}
		// mempool txs take the first slots of the paged sequence, before confirmed history
		for _, entry := range mempoolEntries[mempoolFrom:mempoolTo] {
			if option == AccountDetailsTxidHistory {
				txids = append(txids, entry.Txid)
			} else {
				tx := txmMap[entry.Txid]
				if watchBudget != nil {
					tx, err = w.loadWatchMempoolTx(entry.Txid, watchBudget, addresses)
					if err == ErrWatchPageTooLarge {
						return nil, err
					}
					if err != nil {
						glog.Warning("GetTransaction in watch history page: ", err)
						return nil, ErrWatchMempoolUnavailable
					}
					if tx == nil || tx.Confirmations != 0 {
						return nil, ErrWatchMempoolChanged
					}
					// Pin the response timestamp to the observation used for ordering.
					tx.Blocktime = int64(entry.Time)
				}
				if option == AccountDetailsTxHistorySummary {
					tx = w.summarizeTxForAccount(tx, accountAddrDescs)
				}
				txs = append(txs, tx)
			}
		}
		// get confirmed transactions
		for i := from; i < to; i++ {
			xpubTxid := &txc[i]
			if option == AccountDetailsTxidHistory {
				txids = append(txids, xpubTxid.txid)
			} else {
				tx, err := w.txFromTxid(xpubTxid.txid, bestheight, option, nil, addresses)
				if err != nil {
					return nil, err
				}
				if option == AccountDetailsTxHistorySummary {
					tx = w.summarizeTxForAccount(tx, accountAddrDescs) // SYSCOIN
				}
				txs = append(txs, tx)
			}
		}
	} else {
		txCount = int(data.txCountEstimate)
	}
	addrTxCount := int(data.txCountEstimate)
	usedTokens := 0
	usedAssetTokens := 0 // SYSCOIN
	var tokens []Token
	var tokensAsset []Token // SYSCOIN
	var xpubAddresses map[string]struct{}
	if option > AccountDetailsBasic {
		tokens = make([]Token, 0, 4)
		tokensAsset = make([]Token, 0, 4) // SYSCOIN
		xpubAddresses = make(map[string]struct{})
	}
	for ci, da := range data.addresses {
		for i := range da {
			ad := &da[i]
			if ad.balance != nil {
				usedTokens++
			}
			if option > AccountDetailsBasic {
				token := w.tokenFromXpubAddress(data, ad, int(xd.ChangeIndexes[ci]), xd.AddressIndex(ci, i), option)
				if filter.TokensToReturn == TokensToReturnDerived ||
					filter.TokensToReturn == TokensToReturnUsed && ad.balance != nil ||
					filter.TokensToReturn == TokensToReturnNonzeroBalance && ad.balance != nil && !IsZeroBigInt(&ad.balance.BalanceSat) {
					tokens = append(tokens, token)
				}
				xpubAddresses[token.Name] = struct{}{}
				// SYSCOIN: include SPT balances per derived XPUB address.
				assetTokens, historical, err := w.assetTokensFromXpubAddress(data, ad, int(xd.ChangeIndexes[ci]), xd.AddressIndex(ci, i), option, xpubAssetMempool[string(ad.addrDesc)])
				if err != nil {
					return nil, err
				}
				usedAssetTokens += historical
				for _, assetToken := range assetTokens {
					if filter.TokensToReturn == TokensToReturnDerived ||
						filter.TokensToReturn == TokensToReturnUsed && ad.balance != nil ||
						filter.TokensToReturn == TokensToReturnNonzeroBalance && (assetToken.BalanceSat != nil && !IsZeroBigInt((*big.Int)(assetToken.BalanceSat)) ||
							assetToken.UnconfirmedBalanceSat != nil && !IsZeroBigInt((*big.Int)(assetToken.UnconfirmedBalanceSat))) {
						tokensAsset = append(tokensAsset, assetToken)
					}
				}
			}
		}
	}
	setIsOwnAddresses(txs, xpubAddresses)
	var totalReceived big.Int
	totalReceived.Add(&data.balanceSat, &data.sentSat)

	var secondaryValue float64
	if secondaryCoin != "" {
		ticker := w.fiatRates.GetCurrentTicker("", "")
		balance, err := strconv.ParseFloat((*Amount)(&data.balanceSat).DecimalString(w.chainParser.AmountDecimals()), 64)
		if ticker != nil && err == nil {
			r, found := ticker.Rates[secondaryCoin]
			if found {
				secondaryRate := float64(r)
				secondaryValue = secondaryRate * balance
			}
		}
	}

	var unconfirmedBalanceSat *Amount
	if option > AccountDetailsBasic {
		unconfirmedBalanceSat = (*Amount)(&uBalSat)
	}
	addr := Address{
		Paging:                pg,
		AddrStr:               xpub,
		BalanceSat:            (*Amount)(&data.balanceSat),
		TotalReceivedSat:      (*Amount)(&totalReceived),
		TotalSentSat:          (*Amount)(&data.sentSat),
		Txs:                   txCount,
		AddrTxCount:           addrTxCount,
		UnconfirmedBalanceSat: unconfirmedBalanceSat,
		UnconfirmedTxs:        unconfirmedTxs,
		Transactions:          txs,
		Txids:                 txids,
		UsedTokens:            usedTokens,
		UsedAssetTokens:       usedAssetTokens, // SYSCOIN
		Tokens:                tokens,
		TokensAsset:           tokensAsset, // SYSCOIN
		SecondaryValue:        secondaryValue,
		XPubAddresses:         xpubAddresses,
		AddressAliases:        w.getAddressAliases(addresses),
	}
	glog.V(1).Info("GetXpubAddress ", xpub[:xpubLogPrefix], ", cache ", inCache, ", ", txCount, " txs, ", time.Since(start))
	return &addr, nil
}

// GetXpubUtxo returns unspent outputs for given xpub
func (w *Worker) GetXpubUtxo(xpub string, onlyConfirmed bool, gap int) (Utxos, error) {
	start := time.Now()
	xd, err := w.chainParser.ParseXpub(xpub)
	if err != nil {
		return nil, err
	}
	data, bestheight, inCache, err := w.getXpubDataWithDetail(xd, AccountDetailsBasic, &AddressFilter{
		Vout:          AddressFilterVoutOff,
		OnlyConfirmed: onlyConfirmed,
	}, gap, true)
	if err != nil {
		return nil, err
	}
	mempoolBudget := watchMempoolBudget(xd)
	r := make(Utxos, 0, 8)
	for ci, da := range data.addresses {
		for i := range da {
			ad := &da[i]
			onlyMempool := false
			if ad.balance == nil {
				if onlyConfirmed {
					continue
				}
				onlyMempool = true
			}
			utxos, err := w.getAddrDescUtxo(ad.addrDesc, ad.balance, onlyConfirmed, onlyMempool, &bestheight, mempoolBudget)
			if err != nil {
				return nil, err
			}
			if len(utxos) > 0 {
				// ci is the position in data.addresses, the derivation path needs the configured change index
				t := w.tokenFromXpubAddress(data, ad, int(xd.ChangeIndexes[ci]), xd.AddressIndex(ci, i), AccountDetailsTokens)
				for j := range utxos {
					a := &utxos[j]
					a.Address = t.Name
					a.Path = t.Path
				}
				r = append(r, utxos...)
			}
		}
	}
	sort.Stable(r)
	glog.V(1).Info("GetXpubUtxo ", xpub[:xpubLogPrefix], ", cache ", inCache, ", ", len(r), " utxos,  ", time.Since(start))
	return r, nil
}

// GetXpubBalanceHistory returns history of balance for given xpub. maxTxs bounds
// how many transactions in the requested range (summed across the derived
// addresses) may be aggregated (0 = unlimited); the caller supplies the
// transport-specific cap (WS vs REST). transport labels the emitted metrics with
// the serving surface.
func (w *Worker) GetXpubBalanceHistory(xpub string, fromTimestamp, toTimestamp int64, currencies []string, gap int, groupBy uint32, maxTxs int, transport string) (BalanceHistories, error) {
	var err error
	currencies, err = normalizeFiatCurrencies(currencies)
	if err != nil {
		return nil, err
	}
	bhs := make(BalanceHistories, 0)
	start := time.Now()
	fromUnix, fromHeight, toUnix, toHeight := w.balanceHistoryHeightsFromTo(fromTimestamp, toTimestamp)
	if fromHeight >= toHeight {
		return bhs, nil
	}
	xd, err := w.chainParser.ParseXpub(xpub)
	if err != nil {
		return nil, err
	}
	// Load only the derived addresses and their balances (cheap, shared cache), not
	// AccountDetailsTxidHistory -- that loads every address's full txid history
	// (unbounded, ignoring from/to) before any cap could reject it. Instead query each
	// address's txids within the height range below, bounded to maxTxs+1.
	data, _, inCache, err := w.getXpubData(xd, 0, 1, AccountDetailsBasic, &AddressFilter{
		Vout:          AddressFilterVoutOff,
		OnlyConfirmed: true,
	}, gap)
	if err != nil {
		return nil, err
	}
	selfAddrDesc := make(map[string]struct{})
	for _, da := range data.addresses {
		for i := range da {
			selfAddrDesc[string(da[i].addrDesc)] = struct{}{}
		}
	}
	// Bound the work: each transaction costs a DB read below, so load at most one
	// more than the cap across all derived addresses (overflow detectable), then
	// reject rather than silently truncate.
	var historyBudget *db.ScanBudget
	if xd.Windows != nil {
		historyBudget = &db.ScanBudget{Bytes: watchHistoryBytes, Err: ErrWatchPageTooLarge}
		if maxTxs <= 0 || maxTxs > watchHistoryCount {
			maxTxs = watchHistoryCount
		}
	}
	remaining := maxInt
	if maxTxs > 0 {
		remaining = maxTxs + 1
	}
	type addrTxids struct {
		addrDesc bchain.AddressDescriptor
		txids    []string
	}
	var loaded []addrTxids
	total := 0
	rangeFilter := &AddressFilter{Vout: AddressFilterVoutOff, FromHeight: fromHeight, ToHeight: toHeight}
	for _, da := range data.addresses {
		for i := range da {
			ad := &da[i]
			if ad.balance == nil {
				continue
			}
			txids, err := w.getAddressTxidsBudget(ad.addrDesc, false, rangeFilter, remaining, historyBudget, nil)
			if err != nil {
				return nil, err
			}
			if len(txids) == 0 {
				continue
			}
			loaded = append(loaded, addrTxids{addrDesc: ad.addrDesc, txids: txids})
			total += len(txids)
			if maxTxs > 0 {
				if remaining -= len(txids); remaining <= 0 {
					break
				}
			}
		}
		if maxTxs > 0 && remaining <= 0 {
			break
		}
	}
	if w.metrics != nil {
		w.metrics.BalanceHistoryTxs.With(common.Labels{"transport": transport, "path": "xpub"}).Observe(float64(total))
	}
	if maxTxs > 0 && total > maxTxs {
		if w.metrics != nil {
			w.metrics.BalanceHistoryCapExceeded.With(common.Labels{"transport": transport, "path": "xpub"}).Inc()
		}
		return nil, NewAPIError(fmt.Sprintf("balance history for xpub spans more than %d transactions in the requested range; narrow the from/to range", maxTxs), true)
	}
	for _, at := range loaded {
		txids := at.txids
		for txi := len(txids) - 1; txi >= 0; txi-- {
			bh, err := w.balanceHistoryForTxid(at.addrDesc, txids[txi], fromUnix, toUnix, selfAddrDesc)
			if err != nil {
				return nil, err
			}
			if bh != nil {
				bhs = append(bhs, *bh)
			}
		}
	}
	bha := bhs.SortAndAggregate(groupBy)
	if w.metrics != nil {
		w.metrics.BalanceHistoryPoints.With(common.Labels{"path": "xpub"}).Observe(float64(len(bha)))
	}
	w.setFiatRateToBalanceHistories(bha, currencies, "xpub")
	glog.V(1).Info("GetUtxoBalanceHistory ", xpub[:xpubLogPrefix], ", cache ", inCache, ", blocks ", fromHeight, "-", toHeight, ", count ", len(bha), ",  ", time.Since(start))
	return bha, nil
}
