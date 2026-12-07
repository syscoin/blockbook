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

// Core can support P2MR payments during preparation before the bridge fork.
func TestBridgeRequiresP2MR(t *testing.T) {
	for _, field := range []string{"", `,"bridgeRequiresP2MR":false`, `,"bridgeRequiresP2MR":true`} {
		info := &bchain.ChainInfo{Blocks: 157}
		res := &btc.ResGetBlockChainInfo{}
		res.Result.P2MR = json.RawMessage(`{"genesisHash":"` + strings.Repeat("31", 32) + `","nextBlockHeight":158,"preparationActive":true` + field + `}`)
		attachP2MRPaymentInfo(info, res)
		if info.P2MR == nil {
			t.Fatal("missing P2MR payment status")
		}
		flag := info.P2MR.BridgeRequiresP2MR
		if field == "" {
			if flag != nil {
				t.Fatal("bridge fork status was inferred from payment preparation")
			}
		} else if flag == nil || *flag != strings.HasSuffix(field, "true") {
			t.Fatalf("unexpected bridge fork status for %q", field)
		}
	}
}

func TestBridgeHeightStatus(t *testing.T) {
	genesis := strings.Repeat("31", 32)
	for _, test := range []struct {
		name, fields string
		activation   uint32
		reported     bool
	}{
		{"older Core", "", 0, false},
		{"fork disabled", `,"bridgeActivationHeight":0,"nevmStartHeight":2050`, 0, true},
		{"fork scheduled", `,"bridgeActivationHeight":2315,"nevmStartHeight":2050`, 2315, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := &bchain.ChainInfo{Blocks: 157}
			response := &btc.ResGetBlockChainInfo{}
			response.Result.P2MR = json.RawMessage(`{"genesisHash":"` + genesis + `","nextBlockHeight":158,"preparationActive":true` + test.fields + `}`)
			attachP2MRPaymentInfo(info, response)
			if info.P2MR == nil {
				t.Fatal("missing payment status")
			}
			data, err := json.Marshal(info.P2MR)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Activation *uint32 `json:"bridgeActivationHeight"`
				Start      *uint32 `json:"nevmStartHeight"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if !test.reported {
				if wire.Activation != nil || wire.Start != nil {
					t.Fatalf("inferred fork heights: %s", data)
				}
			} else if wire.Activation == nil || *wire.Activation != test.activation || wire.Start == nil || *wire.Start != 2050 {
				t.Fatalf("unexpected fork heights: %s", data)
			}
		})
	}
}

func TestShrincsPaymentCapability(t *testing.T) {
	for _, c := range []struct {
		chain, prep, field, want string
	}{
		{"regtest", "true", "", ""},
		{"regtest", "true", ",\"shrincsPaymentActive\":false", "false"},
		{"regtest", "true", ",\"shrincsPaymentActive\":true", "true"},
		{"regtest", "false", ",\"shrincsPaymentActive\":true", "false"},
		{"main", "true", ",\"shrincsPaymentActive\":true", "false"},
		{"test", "true", ",\"shrincsPaymentActive\":true", "false"},
		{"signet", "true", ",\"shrincsPaymentActive\":true", "false"},
	} {
		info := &bchain.ChainInfo{Chain: c.chain, Blocks: 157}
		response := &btc.ResGetBlockChainInfo{}
		response.Result.P2MR = json.RawMessage(`{"genesisHash":"` + strings.Repeat("31", 32) + `","nextBlockHeight":158,"preparationActive":` + c.prep + c.field + `}`)
		attachP2MRPaymentInfo(info, response)
		data, err := json.Marshal(info.P2MR)
		if err != nil || info.P2MR == nil {
			t.Fatalf("missing base status for %+v: %v", c, err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		if got := string(wire["shrincsPaymentActive"]); got != c.want {
			t.Fatalf("%+v: got %q", c, got)
		}
	}
}

func TestShrincsOwnerRequiresPaymentAndExplicitOwnerActivation(t *testing.T) {
	for _, tc := range []struct {
		chain, extra string
		want         bool
	}{
		{"regtest", `,"shrincsPaymentActive":true,"shrincsOwnerActive":true`, true},
		{"regtest", `,"shrincsPaymentActive":false,"shrincsOwnerActive":true`, false},
		{"regtest", `,"shrincsOwnerActive":true`, false},
		{"main", `,"shrincsPaymentActive":true,"shrincsOwnerActive":true`, false},
	} {
		info := &bchain.ChainInfo{Blocks: 157, Chain: tc.chain}
		response := &btc.ResGetBlockChainInfo{}
		response.Result.P2MR = json.RawMessage(`{"genesisHash":"28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194","nextBlockHeight":158,"preparationActive":true` + tc.extra + "}")
		attachP2MRPaymentInfo(info, response)
		if info.P2MR == nil || info.P2MR.ShrincsOwnerActive == nil || *info.P2MR.ShrincsOwnerActive != tc.want {
			t.Fatal(tc)
		}
	}
}
