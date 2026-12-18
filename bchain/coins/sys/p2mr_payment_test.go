//go:build unittest

package syscoin

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

func TestP2MRPaymentAddress(t *testing.T) {
	const rootHex = "320c0b77ed6250652e55763edba95fbdbf669c594bd5e978dd419178046192b8"
	const coreAddress = "bcrt1zxgxqkaldvfgx2tj4wcldh22lhklkd8zef027j7xagxghsprpj2uq04s6vq"
	script, err := hex.DecodeString("5220" + rootHex)
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range []string{"regtest", "test", "main"} {
		p := NewSyscoinParser(GetChainParams(network), &btc.Configuration{})
		addresses, searchable, err := p.GetAddressesFromAddrDesc(script)
		if err != nil || !searchable || len(addresses) != 1 {
			t.Fatalf("%s: addresses %v searchable %v err %v", network, addresses, searchable, err)
		}
		if network == "regtest" && addresses[0] != coreAddress {
			t.Fatalf("address %s, Core returned %s", addresses[0], coreAddress)
		}
		desc, err := p.GetAddrDescFromAddress(addresses[0])
		if err != nil || !bytes.Equal(desc, script) || !p.IsAddrDescIndexable(desc) {
			t.Fatalf("index descriptor %x, err %v", desc, err)
		}
		for _, unsupported := range [][]byte{append([]byte{0x53}, script[1:]...), append([]byte{0x52, 0x1f}, script[2:33]...)} {
			if _, searchable, err := p.GetAddressesFromAddrDesc(unsupported); err != nil || searchable {
				t.Fatalf("unexpected classification for %x: searchable %v err %v", unsupported, searchable, err)
			}
		}
	}
}
