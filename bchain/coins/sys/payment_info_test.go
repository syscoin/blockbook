package syscoin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
)

func TestP2MRPaymentInfo(t *testing.T) {
	genesis := strings.Repeat("31", 32)
	for _, test := range []struct {
		name, capability string
		present, active  bool
	}{
		{"active", `{"genesisHash":"` + genesis + `","nextBlockHeight":158,"preparationActive":true}`, true, true},
		{"inactive", `{"genesisHash":"` + genesis + `","nextBlockHeight":158,"preparationActive":false}`, true, false},
		{"older Core", "", false, false},
		{"missing activation", `{"genesisHash":"` + genesis + `","nextBlockHeight":158}`, false, false},
		{"wrong height", `{"genesisHash":"` + genesis + `","nextBlockHeight":157,"preparationActive":true}`, false, false},
		{"malformed genesis", `{"genesisHash":"xyz","nextBlockHeight":158,"preparationActive":true}`, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := &bchain.ChainInfo{Blocks: 157}
			res := &btc.ResGetBlockChainInfo{}
			res.Result.P2MR = json.RawMessage(test.capability)
			attachP2MRPaymentInfo(info, res)
			if (info.P2MR != nil) != test.present {
				t.Fatalf("unexpected capability: %+v", info.P2MR)
			}
			if test.present && (info.P2MR.GenesisHash != genesis || info.P2MR.NextBlockHeight != 158 || info.P2MR.PreparationActive != test.active) {
				t.Fatalf("unexpected rules: %+v", info.P2MR)
			}
		})
	}
}
