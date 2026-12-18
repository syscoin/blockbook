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
	const main = "0000022642db0346b6e01c2a397471f4f12e65d4f4251ec96c1f85367a61a7ab"
	const test = "0000066e1a6b9cfeac8295dce0cc8d9170690a74bc4878cf8a0b412554f5c222"
	const regtest = "28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194"
	const suite = `,"paymentSignatureSuite":"shrincs-sha256-v1"`
	const active = `,"shrincsPaymentActive":true`
	const inactive = `,"shrincsPaymentActive":false`
	const owner = `,"shrincsOwnerActive":true`
	for _, c := range []struct {
		name, chain, genesis, prep, fields, wantPayment, wantOwner string
		recognized                                                 bool
	}{
		{"main", "main", main, "true", active + suite, "true", "", true},
		{"test", "test", test, "true", active + suite + owner, "true", "true", true},
		{"regtest", "regtest", regtest, "true", active + suite + owner, "true", "true", true},
		{"legacy false", "main", main, "true", inactive, "false", "", true},
		{"older Core", "main", main, "true", "", "", "", true},
		{"no preparation", "main", main, "false", active + suite + owner, "", "", false},
		{"payment not active", "main", main, "true", inactive + suite + owner, "", "", false},
		{"wrong genesis", "main", test, "true", active + suite + owner, "", "", false},
		{"unrecognized chain", "signet", test, "true", active + suite, "", "", false},
		{"legacy boolean", "regtest", regtest, "true", active + owner, "", "", false},
		{"active without suite", "main", main, "true", active, "", "", false},
		{"unrecognized suite", "main", main, "true", active + `,"paymentSignatureSuite":"different"`, "", "", false},
		{"suite without activation", "main", main, "true", suite + owner, "", "", false},
		{"explicit empty suite", "main", main, "true", inactive + `,"paymentSignatureSuite":""`, "", "", false},
		{"null activation", "main", main, "true", `,"shrincsPaymentActive":null`, "", "", false},
		{"null suite", "main", main, "true", inactive + `,"paymentSignatureSuite":null`, "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			info := &bchain.ChainInfo{Chain: c.chain, Blocks: 157}
			response := &btc.ResGetBlockChainInfo{}
			// A false bridge activation must not make an unverifiable payment
			// profile look like explicit legacy, even after a good prior snapshot.
			response.Result.P2MR = json.RawMessage(`{"genesisHash":"` + c.genesis + `","nextBlockHeight":158,"preparationActive":true` + suite + active + `}`)
			attachP2MRPaymentInfo(info, response)
			response.Result.P2MR = json.RawMessage(`{"genesisHash":"` + c.genesis + `","nextBlockHeight":158,"bridgeRequiresP2MR":false,"preparationActive":` + c.prep + c.fields + `}`)
			attachP2MRPaymentInfo(info, response)
			if !c.recognized {
				if info.P2MR != nil {
					t.Fatalf("unverifiable payment profile advertised as usable: %+v", info.P2MR)
				}
				return
			}
			if info.P2MR == nil {
				t.Fatal("missing expected payment status")
			}
			data, err := json.Marshal(info.P2MR)
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]json.RawMessage
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if string(wire["shrincsPaymentActive"]) != c.wantPayment || string(wire["shrincsOwnerActive"]) != c.wantOwner {
				t.Fatalf("unexpected activation: %s", data)
			}
			wantSuite := ""
			if c.wantPayment == "true" {
				wantSuite = `"shrincs-sha256-v1"`
			}
			if string(wire["paymentSignatureSuite"]) != wantSuite {
				t.Fatalf("unexpected payment suite: %s", data)
			}
		})
	}
}
