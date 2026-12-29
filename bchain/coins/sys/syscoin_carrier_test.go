//go:build unittest

package syscoin

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/martinboehm/btcd/wire"
	"github.com/martinboehm/btcutil/txscript"
	syscoinwire "github.com/syscoin/syscoinwire/syscoin/wire"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

func carrierPush(data []byte, encoding byte) []byte {
	var prefix []byte
	switch encoding {
	case txscript.OP_PUSHDATA1:
		prefix = []byte{encoding, byte(len(data))}
	case txscript.OP_PUSHDATA2:
		prefix = []byte{encoding, 0, 0}
		binary.LittleEndian.PutUint16(prefix[1:], uint16(len(data)))
	case txscript.OP_PUSHDATA4:
		prefix = []byte{encoding, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(prefix[1:], uint32(len(data)))
	default:
		prefix = []byte{byte(len(data))}
	}
	return append(prefix, data...)
}

func TestSyscoinCarrierPushDecoding(t *testing.T) {
	p := NewSyscoinParser(GetChainParams("main"), &btc.Configuration{})
	data := []byte{1, 2, 3}
	for _, encoding := range []byte{0, txscript.OP_PUSHDATA1, txscript.OP_PUSHDATA2, txscript.OP_PUSHDATA4} {
		t.Run(fmt.Sprintf("push-%x", encoding), func(t *testing.T) {
			script := append([]byte{txscript.OP_RETURN}, carrierPush(data, encoding)...)
			if got := p.TryGetOPReturn(script); !bytes.Equal(got, data) {
				t.Fatalf("payload = %x, want %x", got, data)
			}
			for _, tail := range [][]byte{{txscript.OP_0}, {txscript.OP_1}, {1, 0}} {
				if got := p.TryGetOPReturn(append(bytes.Clone(script), tail...)); got != nil {
					t.Fatalf("complete trailing opcode %x accepted: %x", tail, got)
				}
			}
			// SYSCOIN: the generic Core reader terminates when GetOp fails;
			// truncated suffix bytes must not become allocation or memo data.
			for _, tail := range [][]byte{{1}, {txscript.OP_PUSHDATA1}, {txscript.OP_PUSHDATA2, 0}, {txscript.OP_PUSHDATA4, 0}} {
				if got := p.TryGetOPReturn(append(bytes.Clone(script), tail...)); !bytes.Equal(got, data) {
					t.Fatalf("truncated suffix %x: payload = %x, want %x", tail, got, data)
				}
			}
			commitment := append([]byte{0xaa, 0x21, 0xa9, 0xed}, make([]byte, 32)...)
			prefixed := append([]byte{txscript.OP_RETURN}, carrierPush(commitment, encoding)...)
			prefixed = append(prefixed, carrierPush(data, encoding)...)
			if got := p.TryGetOPReturn(prefixed); !bytes.Equal(got, data) {
				t.Fatalf("witness-prefixed payload = %x, want %x", got, data)
			}
		})
	}
	for _, script := range [][]byte{
		nil, {txscript.OP_RETURN}, {txscript.OP_RETURN, 4, 1, 2, 3},
		{txscript.OP_RETURN, txscript.OP_PUSHDATA4},
		{txscript.OP_RETURN, txscript.OP_PUSHDATA4, 3, 0, 0},
		{txscript.OP_RETURN, txscript.OP_PUSHDATA4, 4, 0, 0, 0, 1, 2, 3},
		{txscript.OP_RETURN, txscript.OP_PUSHDATA4, 0xff, 0xff, 0xff, 0xff},
		append([]byte{txscript.OP_RETURN, 36, 0xaa, 0x21, 0xa9, 0xed}, make([]byte, 32)...),
	} {
		if got := p.TryGetOPReturn(script); got != nil {
			t.Fatalf("malformed carrier %x accepted: %x", script, got)
		}
	}
}

func allocationCarrier(t *testing.T, encoding byte, size int) []byte {
	t.Helper()
	allocation := syscoinwire.AssetAllocationType{VoutAssets: []syscoinwire.AssetOutType{{
		AssetGuid: 123456, Values: []syscoinwire.AssetOutValueType{{N: 0, ValueSat: 100}},
	}}}
	var payload bytes.Buffer
	if err := allocation.Serialize(&payload); err != nil {
		t.Fatal(err)
	}
	if size > 0 {
		// Only allocation indexing is exercised. The synthetic remaining bytes
		// are not an authenticated mint proof.
		payload.Write(make([]byte, size-4-payload.Len()))
	}
	return append([]byte{txscript.OP_RETURN}, carrierPush(payload.Bytes(), encoding)...)
}

func checkCarrierIngestion(t *testing.T, version int32, scripts [][]byte, wantErr bool) {
	t.Helper()
	p := NewSyscoinParser(GetChainParams("main"), &btc.Configuration{})
	tx := wire.NewMsgTx(version)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, []byte{txscript.OP_0}, nil))
	jsonTx := map[string]interface{}{"version": version, "txid": "synthetic", "vin": []interface{}{}}
	outputs := make([]map[string]interface{}, len(scripts))
	for i, script := range scripts {
		tx.AddTxOut(wire.NewTxOut(0, script))
		outputs[i] = map[string]interface{}{"n": i, "value": "0", "scriptPubKey": map[string]string{"hex": hex.EncodeToString(script)}}
	}
	jsonTx["vout"] = outputs
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	jsonRaw, err := json.Marshal(jsonTx)
	if err != nil {
		t.Fatal(err)
	}
	block := wire.NewMsgBlock(&wire.BlockHeader{Version: 1})
	block.AddTransaction(tx)
	var blockRaw bytes.Buffer
	if err := block.Serialize(&blockRaw); err != nil {
		t.Fatal(err)
	}
	readers := map[string]func() (*bchain.Tx, error){
		"raw":  func() (*bchain.Tx, error) { return p.ParseTx(raw.Bytes()) },
		"json": func() (*bchain.Tx, error) { return p.ParseTxFromJson(jsonRaw) },
		"block": func() (*bchain.Tx, error) {
			parsed, err := p.ParseBlock(blockRaw.Bytes())
			if err != nil {
				return nil, err
			}
			if len(parsed.Txs) != 1 {
				t.Fatalf("parsed %d transactions", len(parsed.Txs))
			}
			return &parsed.Txs[0], nil
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			parsed, err := read()
			if wantErr {
				if err == nil {
					t.Fatal("invalid carrier accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			info := parsed.Vout[0].AssetInfo
			if info == nil || info.AssetGuid != 123456 || info.ValueSat.Int64() != 100 {
				t.Fatalf("incorrect indexed allocation: %+v", info)
			}
		})
	}
}

func TestSyscoinCarrierAllocationIngestion(t *testing.T) {
	native := []byte{txscript.OP_1}
	for _, version := range []int32{SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_SYSCOIN, SYSCOIN_TX_VERSION_SYSCOIN_BURN_TO_ALLOCATION, SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM, SYSCOIN_TX_VERSION_ALLOCATION_SEND} {
		for _, encoding := range []byte{0, txscript.OP_PUSHDATA1, txscript.OP_PUSHDATA2, txscript.OP_PUSHDATA4} {
			t.Run(fmt.Sprintf("v%d-push-%x", version, encoding), func(t *testing.T) {
				script := allocationCarrier(t, encoding, 0)
				if version == SYSCOIN_TX_VERSION_ALLOCATION_BURN_TO_NEVM {
					// CBurnSyscoin serializes the allocation followed by a 20-byte destination vector.
					payload := allocationCarrier(t, 0, 0)[2:]
					payload = append(payload, 20)
					payload = append(payload, bytes.Repeat([]byte{1}, 20)...)
					script = append([]byte{txscript.OP_RETURN}, carrierPush(payload, encoding)...)
				}
				checkCarrierIngestion(t, version, [][]byte{native, script, native}, false)
			})
		}
	}
	for _, size := range []int{10000, 10001, 18004, 40000, 40001} {
		for _, last := range []bool{false, true} {
			t.Run(fmt.Sprintf("mint-%d-last-%t", size, last), func(t *testing.T) {
				script := allocationCarrier(t, txscript.OP_PUSHDATA2, size)
				scripts := [][]byte{native, script, native}
				if last {
					scripts[1], scripts[2] = scripts[2], scripts[1]
				}
				checkCarrierIngestion(t, SYSCOIN_TX_VERSION_ALLOCATION_MINT, scripts, false)
			})
		}
	}
}

func TestSyscoinCarrierSelectionErrors(t *testing.T) {
	native := []byte{txscript.OP_1}
	valid := allocationCarrier(t, txscript.OP_PUSHDATA2, 0)
	for name, scripts := range map[string][][]byte{
		"missing":                          {native},
		"empty-before-valid":               {native, {txscript.OP_RETURN}, valid},
		"truncated-before-valid":           {native, {txscript.OP_RETURN, txscript.OP_PUSHDATA4}, valid},
		"oversized-nonreturn-before-valid": {native, bytes.Repeat(native, 10001), valid},
	} {
		t.Run(name, func(t *testing.T) { checkCarrierIngestion(t, SYSCOIN_TX_VERSION_ALLOCATION_SEND, scripts, true) })
	}
}
