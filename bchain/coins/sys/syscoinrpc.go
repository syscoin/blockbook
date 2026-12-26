package syscoin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/golang/glog"
	"github.com/trezor/blockbook/bchain"
	"github.com/trezor/blockbook/bchain/coins/btc"
	"github.com/trezor/blockbook/common"
)

// SyscoinRPC is an interface to JSON-RPC bitcoind service
type SyscoinRPC struct {
	*btc.BitcoinRPC
	NEVMClient *NEVMClient
}

// NewSyscoinRPC returns new SyscoinRPC instance
func NewSyscoinRPC(config json.RawMessage, pushHandler func(notificationType bchain.NotificationType)) (bchain.BlockChain, error) {
	b, err := btc.NewBitcoinRPC(config, pushHandler)
	if err != nil {
		return nil, err
	}

	s := &SyscoinRPC{
		b.(*btc.BitcoinRPC),
		nil,
	}
	s.RPCMarshaler = btc.JSONMarshalerV2{}
	s.ChainConfig.SupportsEstimateFee = false

	return s, nil
}

func (b *SyscoinRPC) GetChainInfo() (*bchain.ChainInfo, error) {
	info, err := b.BitcoinRPC.GetChainInfoWithExtras(attachP2MRPaymentInfo)
	if err != nil || b.ChainConfig.CoinName != "Syscoin Regtest" {
		return info, err
	}
	if info.Chain != "regtest" {
		return nil, fmt.Errorf("Syscoin Regtest requires a regtest backend, got %q", info.Chain)
	}
	// Bitcoin-derived regtest networks share both the chain name and bcrt prefix.
	genesis := syscoinPaymentGenesis(info.Chain)
	blockZero, err := b.GetBlockHash(0)
	if err != nil {
		return nil, err
	}
	if blockZero != genesis || (info.P2MR != nil && info.P2MR.GenesisHash != genesis) {
		return nil, fmt.Errorf("Syscoin Regtest backend genesis does not match")
	}
	return info, nil
}

const shrincsPaymentSignatureSuite = "shrincs-sha256-v1"

// The relay only advertises recognized release rules for the selected Syscoin chain.
func syscoinPaymentGenesis(chain string) string {
	switch chain {
	case "main":
		return "0000022642db0346b6e01c2a397471f4f12e65d4f4251ec96c1f85367a61a7ab"
	case "test":
		return "0000066e1a6b9cfeac8295dce0cc8d9170690a74bc4878cf8a0b412554f5c222"
	case "regtest":
		return "28a2c2d251f46fac05ade79085cbcb2ae4ec67ea24f1f1c7b40a348c00521194"
	default:
		return ""
	}
}

func attachP2MRPaymentInfo(info *bchain.ChainInfo, response *btc.ResGetBlockChainInfo) {
	info.P2MR = nil
	var payment struct {
		GenesisHash            string          `json:"genesisHash"`
		NextBlockHeight        int             `json:"nextBlockHeight"`
		PreparationActive      *bool           `json:"preparationActive"`
		BridgeActivationHeight *uint32         `json:"bridgeActivationHeight"`
		NEVMStartHeight        *uint32         `json:"nevmStartHeight"`
		ShrincsPaymentActive   json.RawMessage `json:"shrincsPaymentActive"`
		PaymentSignatureSuite  json.RawMessage `json:"paymentSignatureSuite"`
		ShrincsOwnerActive     *bool           `json:"shrincsOwnerActive"`
		BridgeRequiresP2MR     *bool           `json:"bridgeRequiresP2MR"`
	}
	if json.Unmarshal(response.Result.P2MR, &payment) != nil || payment.PreparationActive == nil ||
		payment.NextBlockHeight <= 0 || payment.NextBlockHeight-1 != info.Blocks {
		return
	}
	hash, err := hex.DecodeString(payment.GenesisHash)
	if err != nil || len(hash) != 32 {
		return
	}
	var paymentActive *bool
	if len(payment.ShrincsPaymentActive) != 0 {
		var active bool
		switch string(payment.ShrincsPaymentActive) {
		case "true":
			active = true
		case "false":
		default:
			return
		}
		paymentActive = &active
	}
	var signatureSuite string
	if len(payment.PaymentSignatureSuite) != 0 &&
		(json.Unmarshal(payment.PaymentSignatureSuite, &signatureSuite) != nil || signatureSuite != shrincsPaymentSignatureSuite) {
		return
	}
	shrincsActive := paymentActive != nil && *paymentActive
	if shrincsActive || signatureSuite != "" {
		// Never translate an active, unknown or contradictory capability into
		// an explicit legacy result; consumers must fail closed on no snapshot.
		genesis := syscoinPaymentGenesis(info.Chain)
		if !shrincsActive || signatureSuite == "" || !*payment.PreparationActive || genesis == "" || payment.GenesisHash != genesis {
			return
		}
	}
	if payment.ShrincsOwnerActive != nil {
		active := shrincsActive && *payment.ShrincsOwnerActive
		payment.ShrincsOwnerActive = &active
	}
	info.P2MR = &common.P2MRPaymentInfo{
		ShrincsOwnerActive:     payment.ShrincsOwnerActive,
		GenesisHash:            payment.GenesisHash,
		NextBlockHeight:        payment.NextBlockHeight,
		PreparationActive:      *payment.PreparationActive,
		BridgeActivationHeight: payment.BridgeActivationHeight,
		NEVMStartHeight:        payment.NEVMStartHeight,
		ShrincsPaymentActive:   paymentActive,
		PaymentSignatureSuite:  signatureSuite,
		BridgeRequiresP2MR:     payment.BridgeRequiresP2MR,
	}
}

func (b *SyscoinRPC) Shutdown(ctx context.Context) error {
	// Call BitcoinRPC's shutdown first
	if err := b.BitcoinRPC.Shutdown(ctx); err != nil {
		glog.Error("BitcoinRPC.Shutdown error: ", err)
		return err
	}

	// Then shutdown NEVMClient if it exists
	if b.NEVMClient != nil {
		b.NEVMClient.Close()
	}

	return nil
}

// Initialize initializes SyscoinRPC instance.
func (b *SyscoinRPC) Initialize() error {
	ci, err := b.GetChainInfo()
	if err != nil {
		return err
	}
	chainName := ci.Chain

	glog.Info("Chain name ", chainName)
	params := GetChainParams(chainName)

	// always create parser
	b.Parser = NewSyscoinParser(params, b.ChainConfig)
	// parameters for getInfo request
	if params.Net == MainnetMagic {
		b.Testnet = false
		b.Network = "livenet"
	} else {
		b.Testnet = true
		b.Network = "testnet"
	}
	b.NEVMClient, err = NewNEVMClient(b.ChainConfig)
	if err != nil {
		return err
	}
	glog.Info("rpc: block chain ", params.Name)

	return nil
}
func (b *SyscoinRPC) FetchNEVMAssetDetails(assetGuid uint64) (*bchain.Asset, error) {
	return b.NEVMClient.FetchNEVMAssetDetails(assetGuid)
}
func (b *SyscoinRPC) GetContractExplorerBaseURL() string {
	return b.ChainConfig.Web3Explorer
}

func (b *SyscoinRPC) GetSPVProof(hash string) (json.RawMessage, error) {
	glog.V(1).Info("rpc: getspvproof", hash)

	res := btc.ResGetSPVProof{}
	req := btc.CmdGetSPVProof{Method: "syscoingetspvproof"}
	req.Params.Txid = hash
	err := b.Call(&req, &res)

	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, res.Error
	}
	return res.Result, nil
}

// GetTransactionForMempool returns a transaction by the transaction ID.
// It could be optimized for mempool, i.e. without block time and confirmations
func (b *SyscoinRPC) GetTransactionForMempool(txid string) (*bchain.Tx, error) {
	return b.GetTransaction(txid)
}

// SYSCOIN: Syscoin Core sendrawtransaction default maxburnamount is 0.0.
// Governance proposal collateral needs 150 SYS burn allowance.
const (
	defaultSyscoinMaxFeeRate    = "0.10"
	defaultSyscoinMaxBurnAmount = "150"
)

func syscoinSendRawParams(p bchain.SendRawTransactionParams) bchain.SendRawTransactionParams {
	if p.MaxFeeRate == nil || *p.MaxFeeRate == "" {
		s := defaultSyscoinMaxFeeRate
		p.MaxFeeRate = &s
	}
	if p.MaxBurnAmount == nil || *p.MaxBurnAmount == "" {
		s := defaultSyscoinMaxBurnAmount
		p.MaxBurnAmount = &s
	}
	return p
}

// SendRawTransaction overrides BitcoinRPC to apply Syscoin default maxfeerate /
// maxburnamount while preserving upstream's disableAlternativeRPC argument.
func (b *SyscoinRPC) SendRawTransaction(tx string, disableAlternativeRPC bool) (string, error) {
	return b.SendRawTransactionWithOpts(bchain.SendRawTransactionParams{Hex: tx, DisableAlternativeRPC: disableAlternativeRPC})
}

// Forwards maxfeerate / maxburnamount to Syscoin Core sendrawtransaction.
func (b *SyscoinRPC) SendRawTransactionWithOpts(p bchain.SendRawTransactionParams) (string, error) {
	p = syscoinSendRawParams(p)
	return btc.SendRawTransactionWithParams(b.BitcoinRPC, p)
}

var _ bchain.SendRawTransactionOpts = (*SyscoinRPC)(nil)
