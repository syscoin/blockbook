//go:build unittest

// SYSCOIN: Regression coverage for broadcast options and their metrics wrapper.
package coins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/common"
)

func TestSyscoinRegtestRejectsMainBackend(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"chain":"main"}}`))
	}))
	defer backend.Close()
	config, _ := json.Marshal(map[string]string{"coin_name": "Syscoin Regtest", "rpc_url": backend.URL})
	chain, err := BlockChainFactories["Syscoin Regtest"](config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.GetChainInfo(); err == nil || !strings.Contains(err.Error(), "requires a regtest backend") {
		t.Fatalf("wrong-chain result: %v", err)
	}
}

func TestSyscoinRegtestRejectsForeignGenesis(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Method == "getblockhash" {
			_, _ = w.Write([]byte(`{"result":"foreign-genesis"}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"chain":"regtest"}}`))
	}))
	defer backend.Close()
	config, _ := json.Marshal(map[string]string{"coin_name": "Syscoin Regtest", "rpc_url": backend.URL})
	chain, err := BlockChainFactories["Syscoin Regtest"](config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.GetChainInfo(); err == nil || !strings.Contains(err.Error(), "genesis does not match") {
		t.Fatalf("wrong-genesis result: %v", err)
	}
}

func TestSyscoinBroadcastOptionsThroughMetrics(t *testing.T) {
	for _, coin := range []string{"Syscoin", "Syscoin Testnet", "Syscoin Regtest"} {
		t.Run(coin, func(t *testing.T) {
			requests := make(chan []string, 3)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Method string   `json:"method"`
					Params []string `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if request.Method != "sendrawtransaction" {
					t.Errorf("unexpected method %q", request.Method)
				}
				requests <- request.Params
				w.Header().Set("Content-Type", "application/json")
				if len(request.Params) > 0 && request.Params[0] == "rejected" {
					_, _ = w.Write([]byte(`{"error":{"code":-26,"message":"txn-mempool-conflict"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"result":"accepted"}`))
			}))
			defer backend.Close()
			config, err := json.Marshal(map[string]interface{}{"rpc_url": backend.URL, "rpc_timeout": 5})
			if err != nil {
				t.Fatal(err)
			}
			factory, ok := BlockChainFactories[coin]
			if !ok {
				t.Fatalf("missing %s chain factory", coin)
			}
			chain, err := factory(config, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer chain.Shutdown(context.Background())
			metrics := &common.Metrics{
				RPCLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
					Name: "test_syscoin_rpc_latency",
				}, []string{"method", "error"}),
				SendTxRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
					Name: "test_syscoin_send_requests_total",
				}, []string{"status", "reason"}),
			}
			wrapped := &blockChainWithMetrics{b: chain, m: metrics}
			if txid, err := wrapped.SendRawTransaction("default", false); err != nil || txid != "accepted" {
				t.Fatalf("default broadcast = %q, %v", txid, err)
			}
			if got, want := <-requests, []string{"default", "0.10", "150"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("default broadcast params = %v, want %v", got, want)
			}
			maxFeeRate, maxBurnAmount := "0.02", "200"
			if txid, err := wrapped.SendRawTransactionWithOpts(bchain.SendRawTransactionParams{
				Hex: "custom", MaxFeeRate: &maxFeeRate, MaxBurnAmount: &maxBurnAmount,
			}); err != nil || txid != "accepted" {
				t.Fatalf("custom broadcast = %q, %v", txid, err)
			}
			if got, want := <-requests, []string{"custom", "0.02", "200"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("custom broadcast params = %v, want %v", got, want)
			}
			if _, err := wrapped.SendRawTransactionWithOpts(bchain.SendRawTransactionParams{Hex: "rejected"}); err == nil {
				t.Fatal("backend rejection was lost")
			}
			if got, want := <-requests, []string{"rejected", "0.10", "150"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("rejected broadcast params = %v, want %v", got, want)
			}
			for _, expected := range []struct {
				status string
				reason string
				count  float64
			}{
				{bchain.SendTxStatusSuccess, bchain.ReasonOK, 2},
				{bchain.SendTxStatusFailure, bchain.ReasonConflict, 1},
			} {
				var metric dto.Metric
				counter := metrics.SendTxRequests.WithLabelValues(expected.status, expected.reason)
				if err := counter.Write(&metric); err != nil {
					t.Fatal(err)
				}
				if got := metric.GetCounter().GetValue(); got != expected.count {
					t.Errorf("broadcast metric %s/%s = %v, want %v", expected.status, expected.reason, got, expected.count)
				}
			}
		})
	}
}
