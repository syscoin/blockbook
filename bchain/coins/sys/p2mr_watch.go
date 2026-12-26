package syscoin

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/trezor/blockbook/bchain"
)

const maxP2MRWatchRoots = 20
const maxP2MRWatchLength = len("p2mrw1:") + 64 + 4 + 2*10 + 2*64*maxP2MRWatchRoots

// The wallet derives children locally. Each page contains only witness programs.
func (p *SyscoinParser) ParseXpub(input string) (*bchain.XpubDescriptor, error) {
	if !strings.HasPrefix(input, "p2mrw1:") {
		return p.BitcoinLikeParser.ParseXpub(input)
	}
	if len(input) > maxP2MRWatchLength {
		return nil, fmt.Errorf("P2MR watch descriptor exceeds the page limit")
	}
	fields := strings.Split(input, ":")
	if len(fields) != 6 || strings.ToLower(input) != input {
		return nil, fmt.Errorf("invalid P2MR watch descriptor")
	}
	var genesis string
	switch p.Params.Bech32HRPSegwit {
	case "sys":
		genesis = "0000022642db0346b6e01c2a397471f4f12e65d4f4251ec96c1f85367a61a7ab"
	case "tsys":
		genesis = "0000066e1a6b9cfeac8295dce0cc8d9170690a74bc4878cf8a0b412554f5c222"
	case "bcrt":
		genesis = "28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194"
	default:
		return nil, fmt.Errorf("unknown Syscoin watch network")
	}
	if fields[1] != genesis {
		return nil, fmt.Errorf("P2MR watch descriptor is for a different network")
	}
	xd := &bchain.XpubDescriptor{XpubDescriptor: input, Type: bchain.P2MR, ChangeIndexes: []uint32{0, 1}, Windows: make([]bchain.AddressWindow, 2)}
	seen := make(map[string]bool)
	var zero [32]byte
	for branch := range xd.Windows {
		digits := fields[2+branch]
		start, err := strconv.ParseUint(digits, 10, 31)
		if err != nil || strconv.FormatUint(start, 10) != digits {
			return nil, fmt.Errorf("invalid P2MR watch start")
		}
		roots := fields[4+branch]
		if len(roots) == 0 || len(roots)%64 != 0 || len(roots)/64 > maxP2MRWatchRoots || start+uint64(len(roots)/64) > 1<<31 {
			return nil, fmt.Errorf("invalid P2MR watch page size")
		}
		window := &xd.Windows[branch]
		window.Start = uint32(start)
		for i := 0; i < len(roots); i += 64 {
			raw := roots[i : i+64]
			root, err := hex.DecodeString(raw)
			if err != nil || bytes.Equal(root, zero[:]) || seen[raw] {
				return nil, fmt.Errorf("invalid or duplicate P2MR watch root")
			}
			seen[raw] = true
			window.Scripts = append(window.Scripts, append(bchain.AddressDescriptor{0x52, 0x20}, root...))
		}
	}
	xd.ScanKey = strings.Join([]string{fields[0], fields[1], fields[4], fields[5]}, ":")
	return xd, nil
}

func (p *SyscoinParser) DerivationBasePath(xd *bchain.XpubDescriptor) (string, error) {
	if xd.Windows != nil {
		return "p2mr", nil
	}
	return p.BitcoinLikeParser.DerivationBasePath(xd)
}

func (p *SyscoinParser) DeriveAddressDescriptorsFromTo(xd *bchain.XpubDescriptor, branch, from, to uint32) ([]bchain.AddressDescriptor, error) {
	if xd.Windows == nil {
		return p.BitcoinLikeParser.DeriveAddressDescriptorsFromTo(xd, branch, from, to)
	}
	if branch >= uint32(len(xd.Windows)) || from > to || to > uint32(len(xd.Windows[branch].Scripts)) {
		return nil, fmt.Errorf("P2MR watch range exceeds page")
	}
	return xd.Windows[branch].Scripts[from:to], nil
}

func (p *SyscoinParser) DeriveAddressDescriptors(xd *bchain.XpubDescriptor, branch uint32, indices []uint32) ([]bchain.AddressDescriptor, error) {
	if xd.Windows == nil {
		return p.BitcoinLikeParser.DeriveAddressDescriptors(xd, branch, indices)
	}
	if branch >= uint32(len(xd.Windows)) {
		return nil, fmt.Errorf("invalid P2MR watch branch")
	}
	scripts := xd.Windows[branch].Scripts
	result := make([]bchain.AddressDescriptor, len(indices))
	for i, index := range indices {
		if index >= uint32(len(scripts)) {
			return nil, fmt.Errorf("P2MR watch index exceeds page")
		}
		result[i] = scripts[index]
	}
	return result, nil
}
