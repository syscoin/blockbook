package syscoin

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math/big"

	vlq "github.com/bsm/go-vlq"
	"github.com/juju/errors"
	"github.com/martinboehm/btcd/wire"
	"github.com/martinboehm/btcutil"
	"github.com/martinboehm/btcutil/chaincfg"
	"github.com/martinboehm/btcutil/txscript"

	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	"github.com/trezor/blockbook/bchain/coins/utils"
)

// magic numbers
const (
	MainnetMagic wire.BitcoinNet = 0xffcae2ce
	TestnetMagic wire.BitcoinNet = 0xcee2cafe

	SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN int32 = 138
	SYSCOIN_TX_VERSION_SYSCOIN_BURN_TO_ALLOCATION int32 = 139
	SYSCOIN_TX_VERSION_ALLOCATION_MINT            int32 = 140
	SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM    int32 = 141
	SYSCOIN_TX_VERSION_ALLOCATION_SEND            int32 = 142

	maxAddrDescLen = 10000
	maxMemoLen     = 256
)

// chain parameters
var (
	MainNetParams chaincfg.Params
	TestnetParams chaincfg.Params
)

func init() {
	MainNetParams = chaincfg.MainNetParams
	MainNetParams.Net = MainnetMagic

	// Mainnet address encoding magics
	MainNetParams.PubKeyHashAddrID = []byte{63} // base58 prefix: s
	MainNetParams.ScriptHashAddrID = []byte{5}  // base68 prefix: 3
	MainNetParams.Bech32HRPSegwit = "sys"

	TestnetParams = chaincfg.TestNet3Params
	TestnetParams.Net = TestnetMagic

	// Testnet address encoding magics
	TestnetParams.PubKeyHashAddrID = []byte{65}  // base58 prefix: t
	TestnetParams.ScriptHashAddrID = []byte{196} // base58 prefix: 2
	TestnetParams.Bech32HRPSegwit = "tsys"
}

// SyscoinParser handle
type SyscoinParser struct {
	*btc.BitcoinLikeParser
	BaseParser *bchain.BaseParser
}

// NewSyscoinParser returns new SyscoinParser instance
func NewSyscoinParser(params *chaincfg.Params, c *btc.Configuration) *SyscoinParser {
	parser := &SyscoinParser{
		BitcoinLikeParser: btc.NewBitcoinLikeParser(params, c),
	}
	parser.BaseParser = parser.BitcoinLikeParser.BaseParser
	parser.VSizeSupport = true
	return parser
}

// GetAddressesFromAddrDesc also recognizes Syscoin's native P2MR outputs. The
// hidden payment or authority leaf is revealed only when the output is spent.
func (p *SyscoinParser) GetAddressesFromAddrDesc(desc bchain.AddressDescriptor) ([]string, bool, error) {
	addresses, searchable, err := p.BitcoinLikeParser.GetAddressesFromAddrDesc(desc)
	if err == nil && len(addresses) == 1 && len(desc) == 34 && desc[0] == txscript.OP_2 && desc[1] == txscript.OP_DATA_32 {
		searchable = true
	}
	return addresses, searchable, err
}

// SupportsSyscoinAssets marks this Bitcoin-like parser as using the Syscoin SPT
// RocksDB extensions.
func (p *SyscoinParser) SupportsSyscoinAssets() bool {
	return true
}

// Address indexing is bounded separately from allocation carrier decoding.
func (p *SyscoinParser) GetMaxAddrLength() int {
	return maxAddrDescLen
}

// GetChainParams returns network parameters
func GetChainParams(chain string) *chaincfg.Params {
	if !chaincfg.IsRegistered(&chaincfg.MainNetParams) {
		chaincfg.RegisterBitcoinParams()
	}
	if !chaincfg.IsRegistered(&MainNetParams) {
		err := chaincfg.Register(&MainNetParams)
		if err == nil {
			err = chaincfg.Register(&TestnetParams)
		}
		if err != nil {
			panic(err)
		}
	}

	switch chain {
	case "test":
		return &TestnetParams
	case "regtest":
		return &chaincfg.RegressionNetParams
	default:
		return &MainNetParams
	}
}

// UnpackTx unpacks transaction from protobuf byte array
func (p *SyscoinParser) UnpackTx(buf []byte) (*bchain.Tx, uint32, error) {
	tx, height, err := p.BitcoinLikeParser.UnpackTx(buf)
	if err != nil {
		return nil, 0, err
	}
	if err := p.LoadAssets(tx); err != nil {
		return nil, 0, err
	}
	return tx, height, nil
}

func (p *SyscoinParser) txFromMsgTx(t *wire.MsgTx, parseAddresses bool) (bchain.Tx, error) {
	tx := p.BitcoinLikeParser.TxFromMsgTx(t, parseAddresses)
	if err := p.LoadAssets(&tx); err != nil {
		return tx, err
	}
	return tx, nil
}

// TxFromMsgTx converts syscoin wire Tx to bchain.Tx.
func (p *SyscoinParser) TxFromMsgTx(t *wire.MsgTx, parseAddresses bool) bchain.Tx {
	tx, _ := p.txFromMsgTx(t, parseAddresses)
	return tx
}

// ParseTx parses byte array containing transaction and returns Tx struct.
func (p *SyscoinParser) ParseTx(b []byte) (*bchain.Tx, error) {
	t := wire.MsgTx{}
	r := bytes.NewReader(b)
	if err := t.Deserialize(r); err != nil {
		return nil, err
	}
	tx, err := p.txFromMsgTx(&t, true)
	if err != nil {
		return nil, err
	}
	tx.Hex = hex.EncodeToString(b)
	return &tx, nil
}

// ParseTxFromJson parses JSON message containing transaction and returns Tx struct
func (p *SyscoinParser) ParseTxFromJson(msg json.RawMessage) (*bchain.Tx, error) {
	tx, err := p.BaseParser.ParseTxFromJson(msg)
	if err != nil {
		return nil, err
	}
	if err := p.LoadAssets(tx); err != nil {
		return nil, err
	}
	return tx, nil
}

// ParseBlock parses raw block to our Block struct
// it has special handling for Auxpow blocks that cannot be parsed by standard btc wire parse
func (p *SyscoinParser) ParseBlock(b []byte) (*bchain.Block, error) {
	r := bytes.NewReader(b)
	w := wire.MsgBlock{}
	h := wire.BlockHeader{}
	err := h.Deserialize(r)
	if err != nil {
		return nil, err
	}

	if (h.Version & utils.VersionAuxpow) != 0 {
		if err = utils.SkipAuxpow(r); err != nil {
			return nil, err
		}
	}

	err = utils.DecodeTransactions(r, 0, wire.WitnessEncoding, &w)
	if err != nil {
		return nil, err
	}

	txs := make([]bchain.Tx, len(w.Transactions))
	for ti, t := range w.Transactions {
		tx, err := p.txFromMsgTx(t, false)
		if err != nil {
			return nil, errors.Annotatef(err, "transaction %d", ti)
		}
		txs[ti] = tx
	}

	return &bchain.Block{
		BlockHeader: bchain.BlockHeader{
			Prev: h.PrevBlock.String(), // needed for fork detection when parsing raw blocks
			Size: len(b),
			Time: h.Timestamp.Unix(),
		},
		Txs: txs,
	}, nil
}
func (p *SyscoinParser) GetAssetTypeFromVersion(nVersion int32) *bchain.TokenType {
	var ttype bchain.TokenType
	switch nVersion {
	case SYSCOIN_TX_VERSION_ALLOCATION_MINT:
		ttype = bchain.SPTAssetAllocationMintType
	case SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM:
		ttype = bchain.SPTAssetAllocationBurnToNEVMType
	case SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN:
		ttype = bchain.SPTAssetAllocationBurnToSyscoinType
	case SYSCOIN_TX_VERSION_SYSCOIN_BURN_TO_ALLOCATION:
		ttype = bchain.SPTAssetSyscoinBurnToAllocationType
	case SYSCOIN_TX_VERSION_ALLOCATION_SEND:
		ttype = bchain.SPTAssetAllocationSendType
	default:
		return nil
	}
	return &ttype
}

func (p *SyscoinParser) GetAssetsMaskFromVersion(nVersion int32) bchain.AssetsMask {
	switch nVersion {
	case SYSCOIN_TX_VERSION_ALLOCATION_MINT:
		return bchain.AssetAllocationMintMask
	case SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM:
		return bchain.AssetAllocationBurnToNEVMMask
	case SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN:
		return bchain.AssetAllocationBurnToSyscoinMask
	case SYSCOIN_TX_VERSION_SYSCOIN_BURN_TO_ALLOCATION:
		return bchain.AssetSyscoinBurnToAllocationMask
	case SYSCOIN_TX_VERSION_ALLOCATION_SEND:
		return bchain.AssetAllocationSendMask
	default:
		return bchain.BaseCoinMask
	}
}

func (p *SyscoinParser) IsSyscoinMintTx(nVersion int32) bool {
	return nVersion == SYSCOIN_TX_VERSION_ALLOCATION_MINT
}

// note assetsend in core is assettx but its deserialized as allocation, we just care about balances so we can do it in same code for allocations
func (p *SyscoinParser) IsAssetAllocationTx(nVersion int32) bool {
	return nVersion == SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM || nVersion == SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN || nVersion == SYSCOIN_TX_VERSION_SYSCOIN_BURN_TO_ALLOCATION ||
		nVersion == SYSCOIN_TX_VERSION_ALLOCATION_SEND
}

// IsSyscoinRedemption mirrors CTransaction::GetValueOut, including the
// historical redemption versions still present in indexed blocks.
func (p *SyscoinParser) IsSyscoinRedemption(version int32) bool {
	return version == SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN || version == 128 || version == 0x7400
}

func (p *SyscoinParser) IsSyscoinTx(nVersion int32, nHeight uint32) bool {
	return p.IsAssetAllocationTx(nVersion) || p.IsSyscoinMintTx(nVersion)
}

// SYSCOIN: mirror CScript::GetOp without allocating from an untrusted push
// length or applying the 10KB execution limit to already-mined data scripts.
func readSyscoinScriptOp(script []byte) (data, remaining []byte, ok bool) {
	if len(script) == 0 {
		return nil, nil, false
	}
	op := script[0]
	script = script[1:]
	var size uint64
	switch op {
	case txscript.OP_PUSHDATA1:
		if len(script) < 1 {
			return nil, nil, false
		}
		size, script = uint64(script[0]), script[1:]
	case txscript.OP_PUSHDATA2:
		if len(script) < 2 {
			return nil, nil, false
		}
		size, script = uint64(binary.LittleEndian.Uint16(script)), script[2:]
	case txscript.OP_PUSHDATA4:
		if len(script) < 4 {
			return nil, nil, false
		}
		size, script = uint64(binary.LittleEndian.Uint32(script)), script[4:]
	default:
		if op > txscript.OP_PUSHDATA4 {
			return nil, script, true
		}
		size = uint64(op)
	}
	if size > uint64(len(script)) {
		return nil, nil, false
	}
	return script[:int(size)], script[int(size):], true
}

// TryGetOPReturn returns the allocation element consumed by Core's GetSyscoinData.
func (p *SyscoinParser) TryGetOPReturn(script []byte) []byte {
	if len(script) == 0 || script[0] != txscript.OP_RETURN {
		return nil
	}
	data, remaining, ok := readSyscoinScriptOp(script[1:])
	if !ok {
		return nil
	}
	if len(data) >= 36 && bytes.Equal(data[:4], []byte{0xaa, 0x21, 0xa9, 0xed}) {
		data, remaining, ok = readSyscoinScriptOp(remaining)
		if !ok {
			return nil
		}
	}
	// The historical reader rejects another complete opcode, but terminates
	// on an incomplete push. Never include that suffix in the asset payload.
	if _, _, ok := readSyscoinScriptOp(remaining); ok {
		return nil
	}
	return data
}

func (p *SyscoinParser) GetAllocationFromTx(tx *bchain.Tx) (*bchain.AssetAllocation, []byte, error) {
	for _, output := range tx.Vout {
		addrDesc, err := p.GetAddrDescFromVout(&output)
		if err != nil {
			return nil, nil, err
		}
		// SYSCOIN: Core selects the first IsUnspendable output. Carrier
		// recognition must not inherit the separate address-indexing limit.
		if len(addrDesc) > txscript.MaxScriptSize || (len(addrDesc) > 0 && addrDesc[0] == txscript.OP_RETURN) {
			return p.GetAssetAllocationFromDesc(&addrDesc, tx.Version)
		}
	}
	return nil, nil, errors.New("asset allocation data output missing")
}
func (p *SyscoinParser) GetSPTDataFromDesc(addrDesc *bchain.AddressDescriptor) ([]byte, error) {
	script, err := p.GetScriptFromAddrDesc(*addrDesc)
	if err != nil {
		return nil, err
	}
	sptData := p.TryGetOPReturn(script)
	if sptData == nil {
		return nil, errors.New("OP_RETURN empty")
	}
	return sptData, nil
}

func (p *SyscoinParser) GetAssetAllocationFromDesc(addrDesc *bchain.AddressDescriptor, txVersion int32) (*bchain.AssetAllocation, []byte, error) {
	sptData, err := p.GetSPTDataFromDesc(addrDesc)
	if err != nil {
		return nil, nil, err
	}
	return p.GetAssetAllocationFromData(sptData, txVersion)
}

func (p *SyscoinParser) GetAssetAllocationFromData(sptData []byte, txVersion int32) (*bchain.AssetAllocation, []byte, error) {
	var assetAllocation bchain.AssetAllocation
	r := bytes.NewReader(sptData)
	err := assetAllocation.AssetObj.Deserialize(r)
	if err != nil {
		return nil, nil, err
	}
	var memo []byte
	if p.IsAssetAllocationTx(txVersion) && txVersion != SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM && txVersion != SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN {
		memo = make([]byte, maxMemoLen)
		n, _ := r.Read(memo)
		memo = memo[:n]
	}
	return &assetAllocation, memo, nil
}
func (p *SyscoinParser) LoadAssets(tx *bchain.Tx) error {
	if p.IsSyscoinTx(tx.Version, tx.BlockHeight) {
		allocation, memo, err := p.GetAllocationFromTx(tx)
		if err != nil {
			return err
		}
		tx.Memo = memo
		for _, v := range allocation.AssetObj.VoutAssets {
			for _, voutAsset := range v.Values {
				if int(voutAsset.N) >= len(tx.Vout) {
					return errors.Errorf("asset allocation vout index %d out of range", voutAsset.N)
				}
				// store in vout
				tx.Vout[voutAsset.N].AssetInfo = &bchain.AssetInfo{AssetGuid: v.AssetGuid, ValueSat: big.NewInt(voutAsset.ValueSat)}
			}
		}
	}
	return nil
}

func (p *SyscoinParser) WitnessPubKeyHashFromKeyID(keyId []byte) (string, error) {
	addr, err := btcutil.NewAddressWitnessPubKeyHash(keyId, p.BitcoinLikeParser.Params)
	if err != nil {
		return "", err
	}
	return addr.EncodeAddress(), nil
}

func (p *SyscoinParser) PackAssetKey(assetGuid uint64, height uint32) []byte {
	var buf []byte
	varBuf := make([]byte, vlq.MaxLen64)
	l := p.BaseParser.PackVaruint64(assetGuid, varBuf)
	buf = append(buf, varBuf[:l]...)
	// pack height as binary complement to achieve ordering from newest to oldest block
	varBuf = p.BaseParser.PackUint(^height)
	buf = append(buf, varBuf...)
	return buf
}

func (p *SyscoinParser) UnpackAssetKey(buf []byte) (uint64, uint32) {
	assetGuid, l := p.BaseParser.UnpackVaruint64(buf)
	height := p.BaseParser.UnpackUint(buf[l:])
	// height is packed in binary complement, convert it
	return assetGuid, ^height
}

func (p *SyscoinParser) PackAssetTxIndex(txAsset *bchain.TxAsset) []byte {
	var buf []byte
	varBuf := make([]byte, vlq.MaxLen64)
	l := p.BaseParser.PackVaruint(uint(len(txAsset.Txs)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for _, txAssetIndex := range txAsset.Txs {
		varBuf = p.BaseParser.PackUint(uint32(txAssetIndex.Type))
		buf = append(buf, varBuf...)
		buf = append(buf, txAssetIndex.BtxID...)
	}
	return buf
}

func (p *SyscoinParser) UnpackAssetTxIndex(buf []byte) []*bchain.TxAssetIndex {
	var txAssetIndexes []*bchain.TxAssetIndex
	len := p.BaseParser.PackedTxidLen()
	numTxIndexes, l := p.BaseParser.UnpackVaruint(buf)
	if numTxIndexes > 0 {
		txAssetIndexes = make([]*bchain.TxAssetIndex, numTxIndexes)
		for i := uint(0); i < numTxIndexes; i++ {
			var txIndex bchain.TxAssetIndex
			txIndex.Type = bchain.AssetsMask(p.BaseParser.UnpackUint(buf[l:]))
			l += 4
			txIndex.BtxID = append([]byte(nil), buf[l:l+len]...)
			l += len
			txAssetIndexes[i] = &txIndex
		}
	}
	return txAssetIndexes
}

func (p *SyscoinParser) AppendAssetInfo(assetInfo *bchain.AssetInfo, buf []byte, varBuf []byte) []byte {
	l := p.BaseParser.PackVaruint64(assetInfo.AssetGuid, varBuf)
	buf = append(buf, varBuf[:l]...)
	l = p.BaseParser.PackBigint(assetInfo.ValueSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	return buf
}

func (p *SyscoinParser) UnpackAssetInfo(assetInfo *bchain.AssetInfo, buf []byte) int {
	var l int
	assetInfo.AssetGuid, l = p.BaseParser.UnpackVaruint64(buf)
	valueSat, al := p.BaseParser.UnpackBigint(buf[l:])
	assetInfo.ValueSat = &valueSat
	l += al
	return l
}

func (p *SyscoinParser) appendTxInput(txi *bchain.TxInput, buf []byte, varBuf []byte) []byte {
	l := p.BaseParser.PackVaruint(uint(len(txi.AddrDesc)), varBuf)
	buf = append(buf, varBuf[:l]...)
	buf = append(buf, txi.AddrDesc...)
	l = p.BaseParser.PackBigint(&txi.ValueSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	return buf
}

func (p *SyscoinParser) appendTxOutput(txo *bchain.TxOutput, buf []byte, varBuf []byte) []byte {
	addrDescLen := len(txo.AddrDesc)
	if txo.Spent {
		addrDescLen = ^addrDescLen
	}
	l := vlq.PutInt(varBuf, int64(addrDescLen))
	buf = append(buf, varBuf[:l]...)
	buf = append(buf, txo.AddrDesc...)
	l = p.BaseParser.PackBigint(&txo.ValueSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	return buf
}

func (p *SyscoinParser) unpackTxInput(ti *bchain.TxInput, buf []byte) int {
	addrDescLen, l := p.BaseParser.UnpackVaruint(buf)
	offset := l
	ti.AddrDesc = append([]byte(nil), buf[offset:offset+int(addrDescLen)]...)
	offset += int(addrDescLen)
	var valueLen int
	ti.ValueSat, valueLen = p.BaseParser.UnpackBigint(buf[offset:])
	return offset + valueLen
}

func (p *SyscoinParser) unpackTxOutput(to *bchain.TxOutput, buf []byte) int {
	addrDescLen, l := vlq.Int(buf)
	if addrDescLen < 0 {
		to.Spent = true
		addrDescLen = ^addrDescLen
	}
	offset := l
	to.AddrDesc = append([]byte(nil), buf[offset:offset+int(addrDescLen)]...)
	offset += int(addrDescLen)
	var valueLen int
	to.ValueSat, valueLen = p.BaseParser.UnpackBigint(buf[offset:])
	return offset + valueLen
}

func (p *SyscoinParser) PackTxAddresses(ta *bchain.TxAddresses, buf []byte, varBuf []byte) []byte {
	buf = buf[:0]
	// pack version info for syscoin to detect sysx tx types
	l := p.BaseParser.PackVaruint(uint(ta.Version), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = p.BaseParser.PackVaruint(uint(ta.Height), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = p.BaseParser.PackVaruint(uint(len(ta.Inputs)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for i := range ta.Inputs {
		ti := &ta.Inputs[i]
		buf = p.appendTxInput(ti, buf, varBuf)
		if ti.AssetInfo != nil {
			l = p.BaseParser.PackVaruint(1, varBuf)
			buf = append(buf, varBuf[:l]...)
			buf = p.AppendAssetInfo(ti.AssetInfo, buf, varBuf)
		} else {
			l = p.BaseParser.PackVaruint(0, varBuf)
			buf = append(buf, varBuf[:l]...)
		}
	}
	l = p.BaseParser.PackVaruint(uint(len(ta.Outputs)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for i := range ta.Outputs {
		to := &ta.Outputs[i]
		buf = p.appendTxOutput(to, buf, varBuf)
		if to.AssetInfo != nil {
			l = p.BaseParser.PackVaruint(1, varBuf)
			buf = append(buf, varBuf[:l]...)
			buf = p.AppendAssetInfo(to.AssetInfo, buf, varBuf)
		} else {
			l = p.BaseParser.PackVaruint(0, varBuf)
			buf = append(buf, varBuf[:l]...)
		}
	}
	buf = append(buf, p.BaseParser.PackVarBytes(ta.Memo)...)
	return buf
}

func (p *SyscoinParser) UnpackTxAddresses(buf []byte) (*bchain.TxAddresses, error) {
	ta := bchain.TxAddresses{}
	// unpack version info for syscoin to detect sysx tx types
	version, l := p.BaseParser.UnpackVaruint(buf)
	ta.Version = int32(version)
	height, ll := p.BaseParser.UnpackVaruint(buf[l:])
	ta.Height = uint32(height)
	l += ll
	inputs, ll := p.BaseParser.UnpackVaruint(buf[l:])
	l += ll
	ta.Inputs = make([]bchain.TxInput, inputs)
	for i := uint(0); i < inputs; i++ {
		ti := &ta.Inputs[i]
		l += p.unpackTxInput(ti, buf[l:])
		assetInfoFlag, ll := p.BaseParser.UnpackVaruint(buf[l:])
		l += ll
		if assetInfoFlag == 1 {
			ti.AssetInfo = &bchain.AssetInfo{}
			l += p.UnpackAssetInfo(ti.AssetInfo, buf[l:])
		}
	}
	outputs, ll := p.BaseParser.UnpackVaruint(buf[l:])
	l += ll
	ta.Outputs = make([]bchain.TxOutput, outputs)
	for i := uint(0); i < outputs; i++ {
		to := &ta.Outputs[i]
		l += p.unpackTxOutput(to, buf[l:])
		assetInfoFlag, ll := p.BaseParser.UnpackVaruint(buf[l:])
		l += ll
		if assetInfoFlag == 1 {
			to.AssetInfo = &bchain.AssetInfo{}
			l += p.UnpackAssetInfo(to.AssetInfo, buf[l:])
		}
	}
	ta.Memo, _ = p.BaseParser.UnpackVarBytes(buf[l:])
	return &ta, nil
}

func (p *SyscoinParser) UnpackAddrBalance(buf []byte, txidUnpackedLen int, detail bchain.AddressBalanceDetail) (*bchain.AddrBalance, error) {
	txs, l := p.BaseParser.UnpackVaruint(buf)
	sentSat, sl := p.BaseParser.UnpackBigint(buf[l:])
	balanceSat, bl := p.BaseParser.UnpackBigint(buf[l+sl:])
	l = l + sl + bl
	ab := &bchain.AddrBalance{
		Txs:        uint32(txs),
		SentSat:    sentSat,
		BalanceSat: balanceSat,
	}
	// unpack asset balance information
	numAssetBalances, ll := p.BaseParser.UnpackVaruint(buf[l:])
	l += ll
	if numAssetBalances > 0 {
		ab.AssetBalances = make(map[uint64]*bchain.AssetBalance, numAssetBalances)
		for i := uint(0); i < numAssetBalances; i++ {
			asset, ll := p.BaseParser.UnpackVaruint64(buf[l:])
			l += ll
			balancevalue, ll := p.BaseParser.UnpackBigint(buf[l:])
			l += ll
			sentvalue, ll := p.BaseParser.UnpackBigint(buf[l:])
			l += ll
			transfers, ll := p.BaseParser.UnpackVaruint(buf[l:])
			l += ll
			ab.AssetBalances[asset] = &bchain.AssetBalance{Transfers: uint32(transfers), SentSat: &sentvalue, BalanceSat: &balancevalue}
		}
	}
	if detail != bchain.AddressBalanceDetailNoUTXO {
		// estimate the size of utxos to avoid reallocation
		ab.Utxos = make([]bchain.Utxo, 0, len(buf[l:])/txidUnpackedLen+4)
		// ab.UtxosMap = make(map[string]int, cap(ab.Utxos))
		for len(buf[l:]) >= txidUnpackedLen+4 {
			btxID := append([]byte(nil), buf[l:l+txidUnpackedLen]...)
			l += txidUnpackedLen
			vout, ll := p.BaseParser.UnpackVaruint(buf[l:])
			l += ll
			height, ll := p.BaseParser.UnpackVaruint(buf[l:])
			l += ll
			valueSat, ll := p.BaseParser.UnpackBigint(buf[l:])
			l += ll
			u := bchain.Utxo{
				BtxID:    btxID,
				Vout:     int32(vout),
				Height:   uint32(height),
				ValueSat: valueSat,
			}
			assetInfoFlag, ll := p.BaseParser.UnpackVaruint(buf[l:])
			l += ll
			if assetInfoFlag == 1 {
				u.AssetInfo = &bchain.AssetInfo{}
				l += p.UnpackAssetInfo(u.AssetInfo, buf[l:])
			}
			if detail == bchain.AddressBalanceDetailUTXO {
				ab.Utxos = append(ab.Utxos, u)
			} else {
				ab.AddUtxo(&u)
			}
		}
	}
	return ab, nil
}

func (p *SyscoinParser) PackAddrBalance(ab *bchain.AddrBalance, buf, varBuf []byte) []byte {
	buf = buf[:0]
	l := p.BaseParser.PackVaruint(uint(ab.Txs), varBuf)
	buf = append(buf, varBuf[:l]...)
	l = p.BaseParser.PackBigint(&ab.SentSat, varBuf)
	buf = append(buf, varBuf[:l]...)
	l = p.BaseParser.PackBigint(&ab.BalanceSat, varBuf)
	buf = append(buf, varBuf[:l]...)

	// pack asset balance information
	l = p.BaseParser.PackVaruint(uint(len(ab.AssetBalances)), varBuf)
	buf = append(buf, varBuf[:l]...)
	for key, value := range ab.AssetBalances {
		l = p.BaseParser.PackVaruint64(key, varBuf)
		buf = append(buf, varBuf[:l]...)
		l = p.BaseParser.PackBigint(value.BalanceSat, varBuf)
		buf = append(buf, varBuf[:l]...)
		l = p.BaseParser.PackBigint(value.SentSat, varBuf)
		buf = append(buf, varBuf[:l]...)
		l = p.BaseParser.PackVaruint(uint(value.Transfers), varBuf)
		buf = append(buf, varBuf[:l]...)
	}
	for _, utxo := range ab.Utxos {
		// if Vout < 0, utxo is marked as spent
		if utxo.Vout >= 0 {
			buf = append(buf, utxo.BtxID...)
			l = p.BaseParser.PackVaruint(uint(utxo.Vout), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = p.BaseParser.PackVaruint(uint(utxo.Height), varBuf)
			buf = append(buf, varBuf[:l]...)
			l = p.BaseParser.PackBigint(&utxo.ValueSat, varBuf)
			buf = append(buf, varBuf[:l]...)
			if utxo.AssetInfo != nil {
				l = p.BaseParser.PackVaruint(1, varBuf)
				buf = append(buf, varBuf[:l]...)
				buf = p.AppendAssetInfo(utxo.AssetInfo, buf, varBuf)
			} else {
				l = p.BaseParser.PackVaruint(0, varBuf)
				buf = append(buf, varBuf[:l]...)
			}
		}
	}
	return buf
}

func (p *SyscoinParser) PackedTxIndexLen() int {
	return p.BaseParser.PackedTxidLen() + 1
}

func (p *SyscoinParser) UnpackTxIndexType(buf []byte) (bchain.AssetsMask, int) {
	maskUint, l := p.BaseParser.UnpackVaruint(buf)
	return bchain.AssetsMask(maskUint), l
}

func (p *SyscoinParser) UnpackTxIndexAssets(assetGuids *[]uint64, buf *[]byte) uint {
	numAssets, l := p.BaseParser.UnpackVaruint(*buf)
	*buf = (*buf)[l:]
	for k := uint(0); k < numAssets; k++ {
		assetGuidUint, l := p.BaseParser.UnpackVaruint64(*buf)
		*assetGuids = append(*assetGuids, assetGuidUint)
		*buf = (*buf)[l:]
	}
	return numAssets
}

func (p *SyscoinParser) PackTxIndexes(txi []bchain.TxIndexes) []byte {
	buf := make([]byte, 0, 34)
	bvout := make([]byte, vlq.MaxLen32)
	varBuf := make([]byte, vlq.MaxLen64)
	// store the txs in reverse order for ordering from newest to oldest
	for j := len(txi) - 1; j >= 0; j-- {
		t := &txi[j]
		l := p.BaseParser.PackVaruint(uint(t.Type), bvout)
		buf = append(buf, bvout[:l]...)
		buf = append(buf, []byte(t.BtxID)...)
		for i, index := range t.Indexes {
			index <<= 1
			if i == len(t.Indexes)-1 {
				index |= 1
			}
			l := p.BaseParser.PackVarint32(index, bvout)
			buf = append(buf, bvout[:l]...)
		}
		l = p.BaseParser.PackVaruint(uint(len(t.Assets)), bvout)
		buf = append(buf, bvout[:l]...)
		for _, asset := range t.Assets {
			l = p.BaseParser.PackVaruint64(asset, varBuf)
			buf = append(buf, varBuf[:l]...)
		}
	}
	return buf
}

func (p *SyscoinParser) PackAsset(asset *bchain.Asset) ([]byte, error) {
	buf := make([]byte, 0, 315)
	varBuf := make([]byte, vlq.MaxLen64)
	l := p.BaseParser.PackVaruint(uint(asset.Transactions), varBuf)
	buf = append(buf, varBuf[:l]...)
	buf = append(buf, p.BaseParser.PackVarBytes(asset.MetaData)...)
	var buffer bytes.Buffer
	err := asset.AssetObj.Serialize(&buffer)
	if err != nil {
		return nil, err
	}
	buf = append(buf, buffer.Bytes()...)
	return buf, nil
}

func (p *SyscoinParser) UnpackAsset(buf []byte) (*bchain.Asset, error) {
	var asset bchain.Asset
	var ll = 0
	transactions, l := p.BaseParser.UnpackVaruint(buf)
	asset.Transactions = uint32(transactions)
	asset.MetaData, ll = p.BaseParser.UnpackVarBytes(buf[l:])
	l += ll
	r := bytes.NewReader(buf[l:])
	err := asset.AssetObj.Deserialize(r)
	if err != nil {
		return nil, err
	}
	return &asset, nil
}
