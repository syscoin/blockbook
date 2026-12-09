//go:build unittest

package syscoin

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/trezor/blockbook/bchain/coins/btc"
)

func TestP2MRWatchWindow(t *testing.T) {
	const genesis = "28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194"
	prefix := "p2mrw1:" + genesis + ":"
	a, b, c := strings.Repeat("12", 32), strings.Repeat("34", 32), strings.Repeat("56", 32)
	parser := NewSyscoinParser(GetChainParams("regtest"), &btc.Configuration{})
	descriptor := prefix + "12:51:" + a + b + ":" + c
	xd, err := parser.ParseXpub(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if xd.AddressIndex(0, 1) != 13 || xd.AddressIndex(1, 0) != 51 {
		t.Fatal("lost watch page offset")
	}
	base, err := parser.DerivationBasePath(xd)
	if err != nil || base != "p2mr" {
		t.Fatal(base, err)
	}
	for branch, want := range [][]string{{a, b}, {c}} {
		scripts, err := parser.DeriveAddressDescriptorsFromTo(xd, uint32(branch), 0, uint32(len(want)))
		if err != nil || len(scripts) != len(want) {
			t.Fatal(scripts, err)
		}
		for i, r := range want {
			if hex.EncodeToString(scripts[i]) != "5220"+r {
				t.Fatal("incorrect witness program")
			}
			path := fmt.Sprintf("%s/%d/%d", base, branch, xd.AddressIndex(branch, i))
			address, searchable, err := parser.GetAddressesFromAddrDesc(scripts[i])
			if !searchable || err != nil || len(address) != 1 {
				t.Fatalf("%s: %v %v", path, address, err)
			}
		}
	}
	for _, invalid := range []string{
		prefix + "0:0:" + a + ":" + a, prefix + "0:0:" + a + a + ":" + b, prefix + "0:0::" + c,
		prefix + "00:0:" + a + ":" + b, prefix + "-1:0:" + a + ":" + b, prefix + "2147483647:0:" + a + b + ":" + c,
		prefix + "0:0:" + strings.Repeat("00", 32) + ":" + c, prefix + "0:0:" + strings.Repeat("ff", 31) + ":" + c,
		strings.ToUpper(descriptor), prefix + "0:0:" + strings.Repeat(a, 21) + ":" + b,
	} {
		if _, err := parser.ParseXpub(invalid); err == nil {
			t.Fatal("accepted invalid descriptor")
		}
	}
	if _, err := NewSyscoinParser(GetChainParams("test"), &btc.Configuration{}).ParseXpub(descriptor); err == nil {
		t.Fatal("cross-network watch descriptor")
	}
	if _, err := parser.DeriveAddressDescriptorsFromTo(xd, 0, 0, 3); err == nil {
		t.Fatal("unbounded watch range")
	}
}
