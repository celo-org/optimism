package derive

import (
	"bytes"
	_ "embed"
	"fmt"
	"math/big"

	"github.com/ethereum-optimism/optimism/op-core/forks"
	"github.com/ethereum-optimism/optimism/op-core/predeploys"
	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/ethereum-optimism/optimism/op-service/bigs"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
)

// CgtV2TotalSupply is CeloTokenL1.TOTAL_MARKET_CAP in wei.
// Source: celo-contracts/v6.0.0 at 0296412d673a666af6236efa1f615032b1f1c424.
const CgtV2TotalSupply = "1000000000000000000000000000"

// TODO(celo-org/celo-blockchain-planning#1466): replace for each network after its L1 bridge deployment.
// This temporary address is not a deployed production bridge.
var cgtV2TemporaryL1Bridge = common.HexToAddress("0x00000000000000000000000000000000c6700001")

type cgtV2NetworkParams struct {
	bridge      common.Address
	totalSupply string
	bundle      []byte
	// The protocol hash is pinned independently of the embedded artifact.
	retryBundleHash common.Hash
}

// Production profiles never select the synthetic NUT bundle.
var cgtV2Networks = map[uint64]cgtV2NetworkParams{
	params.CeloMainnetChainID: {bridge: cgtV2TemporaryL1Bridge, totalSupply: CgtV2TotalSupply, bundle: cgtV2MainnetBundle},
	params.CeloSepoliaChainID: {bridge: cgtV2TemporaryL1Bridge, totalSupply: CgtV2TotalSupply, bundle: cgtV2SepoliaBundle},
	params.CeloChaosChainID: {
		bridge:          common.HexToAddress("0x3331b21980d37e1d83055bdfed9a949d213910ec"),
		totalSupply:     CgtV2TotalSupply,
		bundle:          cgtV2ChaosBundle,
		retryBundleHash: common.HexToHash("0x355057a8ed6be52ee1f79961732cb29a7a72ba5e01bd32a3962a01c21b4de4b1"),
	},
}

// Synthetic profile matching the frozen contract/NUT fixtures, not a production default.
const cgtV2FixtureChainID uint64 = 1337

var cgtV2FixtureParams = cgtV2NetworkParams{
	bridge:          common.HexToAddress("0xcc"),
	totalSupply:     "1000",
	retryBundleHash: common.HexToHash("0xdf4b9e639dee5da17fd51c194fb2709f3d5f1b995ec26682cb8d68308eff49f2"),
}

func cgtV2Params(chainID uint64) (cgtV2NetworkParams, bool) {
	if chainID == cgtV2FixtureChainID {
		network := cgtV2FixtureParams
		network.bundle = cgtV2FixtureBundle
		return network, true
	}
	network, ok := cgtV2Networks[chainID]
	return network, ok
}

func (p cgtV2NetworkParams) reserveSeed(migratedAmount *big.Int) (*big.Int, bool) {
	supply, ok := new(big.Int).SetString(p.totalSupply, 10)
	if !ok {
		return nil, false
	}
	return cgtV2ReserveSeed(supply, migratedAmount)
}

func cgtV2ReserveSeed(supply, migratedAmount *big.Int) (*big.Int, bool) {
	if supply == nil || supply.Sign() < 0 || supply.BitLen() > 256 || migratedAmount == nil || migratedAmount.Sign() < 0 || migratedAmount.Cmp(supply) > 0 {
		return nil, false
	}
	return new(big.Int).Sub(supply, migratedAmount), true
}

// Synthetic chain 1337 only.
// Provenance and cross-client vectors are stored beside this fixture.
//
//go:embed testdata/cgtv2/cgtv2-fixture-nut-bundle.json
var cgtV2FixtureBundle []byte

//go:embed upgrades/cgtv2/mainnet.json
var cgtV2MainnetBundle []byte

//go:embed upgrades/cgtv2/sepolia.json
var cgtV2SepoliaBundle []byte

//go:embed upgrades/cgtv2/chaos.json
var cgtV2ChaosBundle []byte

var cgtV2Intents = [...]string{
	"L1BlockCGT deployment",
	"L2ToL1MessagePasserCGT deployment",
	"NativeAssetLiquidity deployment",
	"LiquidityController deployment",
	"CeloGasBridgeL2 deployment",
	"CeloSequencerFeeVault deployment",
	"L1BlockCGT upgrade",
	"L2ToL1MessagePasserCGT upgrade",
	"NativeAssetLiquidity upgrade",
	"LiquidityController upgrade and initialize",
	"CeloGasBridgeL2 upgrade and initialize",
	"CeloSequencerFeeVault upgrade and initialize",
	"CeloGasBridgeL2 minter authorization",
	"LiquidityController ownership transfer",
	"L2CrossDomainMessenger deployment",
	"L2CrossDomainMessenger upgrade",
	"CGTv2 flag enable",
}

// Fixture gas limits: seven 6M deployments, ten 500k direct calls,
// and 100k reserve funding. The v6 ProxyAdmin remains unchanged.
const cgtV2FundingGas uint64 = 100_000
const cgtV2UpgradeGas uint64 = 47_100_000

var cgtV2FundingSource = (&UpgradeDepositSource{Intent: "Celo: CGTv2 Reserve Funding"}).SourceHash()

func cgtV2NUTBundle(chainID uint64) (*nutBundle, error) {
	network, ok := cgtV2Params(chainID)
	if !ok {
		return nil, fmt.Errorf("CGTv2 unsupported chain %d", chainID)
	}
	bundle, err := readCgtV2NUTBundle(network.bundle)
	if err == nil && len(bundle.Transactions) == 0 {
		return nil, fmt.Errorf("CGTv2 upgrade bundle is unresolved for chain %d", chainID)
	}
	return bundle, err
}

func readCgtV2NUTBundle(data []byte) (*nutBundle, error) {
	bundle, err := readNUTBundle(forks.Name("cgtv2"), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if len(bundle.Transactions) == 0 {
		return bundle, nil
	}
	if len(bundle.Transactions) != len(cgtV2Intents) {
		return nil, fmt.Errorf("CGTv2 invalid static transaction count")
	}
	for i, tx := range bundle.Transactions {
		if tx.Intent != cgtV2Intents[i] || tx.GasLimit == 0 {
			return nil, fmt.Errorf("CGTv2 invalid static transaction %d", i)
		}
	}
	if _, err := cgtV2BundleGas(bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}

func cgtV2BundleGas(bundle *nutBundle) (uint64, error) {
	total := cgtV2FundingGas
	for _, tx := range bundle.Transactions {
		if tx.GasLimit > ^uint64(0)-total {
			return 0, fmt.Errorf("CGTv2 upgrade gas overflow")
		}
		total += tx.GasLimit
	}
	return total, nil
}

// CgtV2Profile describes a compiled initial activation.
type CgtV2Profile struct {
	Bridge         common.Address
	TotalSupply    string
	StaticDeposits []hexutil.Bytes
}

// CgtV2ProfileForChain returns the compiled profile, or nil if it is unresolved.
func CgtV2ProfileForChain(chainID *big.Int) (*CgtV2Profile, error) {
	if chainID == nil || !chainID.IsUint64() {
		return nil, nil
	}
	network, ok := cgtV2Params(bigs.Uint64Strict(chainID))
	if !ok || network.bridge == (common.Address{}) || network.bridge == cgtV2TemporaryL1Bridge {
		return nil, nil
	}
	bundle, err := readCgtV2NUTBundle(network.bundle)
	if err != nil {
		return nil, fmt.Errorf("read compiled CGTv2 bundle for chain %s: %w", chainID, err)
	}
	if len(bundle.Transactions) == 0 {
		return nil, nil
	}
	txs, err := bundle.toDepositTransactions()
	if err != nil {
		return nil, err
	}
	return &CgtV2Profile{Bridge: network.bridge, TotalSupply: network.totalSupply, StaticDeposits: txs}, nil
}

// CgtV2UpgradeGas returns the selected network bundle's checked one-time allowance.
func CgtV2UpgradeGas(chainID *big.Int) (uint64, error) {
	if chainID == nil || !chainID.IsUint64() {
		return 0, fmt.Errorf("CGTv2 unsupported chain %v", chainID)
	}
	bundle, err := cgtV2NUTBundle(bigs.Uint64Strict(chainID))
	if err != nil {
		return 0, err
	}
	return cgtV2BundleGas(bundle)
}

// CgtV2UpgradeTransactions builds static upgrade deposits and dynamic reserve funding.
// The exact amount is authenticated by derivation from the EscrowSeeded receipt.
func CgtV2UpgradeTransactions(chainID, migratedAmount *big.Int) ([]hexutil.Bytes, uint64, error) {
	if chainID == nil || !chainID.IsUint64() {
		return nil, 0, fmt.Errorf("CGTv2 unsupported chain %v", chainID)
	}
	network, ok := cgtV2Params(bigs.Uint64Strict(chainID))
	if !ok {
		return nil, 0, fmt.Errorf("CGTv2 unsupported chain %v", chainID)
	}
	reserve, ok := network.reserveSeed(migratedAmount)
	if !ok {
		return nil, 0, fmt.Errorf("CGTv2 migrated amount exceeds fixed total supply or is invalid")
	}
	bundle, err := cgtV2NUTBundle(bigs.Uint64Strict(chainID))
	if err != nil {
		return nil, 0, err
	}
	return cgtV2UpgradeTransactions(bundle, reserve)
}

// CgtV2UpgradeTransactionsFromBundle builds the same upgrade deposits as derivation
// from an explicit NUT artifact and supply, for use by network-independent tooling.
func CgtV2UpgradeTransactionsFromBundle(data []byte, totalSupply, migratedAmount *big.Int) ([]hexutil.Bytes, uint64, error) {
	reserve, ok := cgtV2ReserveSeed(totalSupply, migratedAmount)
	if !ok {
		return nil, 0, fmt.Errorf("CGTv2 migrated amount exceeds fixed total supply or is invalid")
	}
	bundle, err := readCgtV2NUTBundle(data)
	if err != nil {
		return nil, 0, err
	}
	if len(bundle.Transactions) == 0 {
		return nil, 0, fmt.Errorf("CGTv2 upgrade bundle is empty")
	}
	return cgtV2UpgradeTransactions(bundle, reserve)
}

func cgtV2UpgradeTransactions(bundle *nutBundle, reserve *big.Int) ([]hexutil.Bytes, uint64, error) {
	txs, err := bundle.toDepositTransactions()
	if err != nil {
		return nil, 0, err
	}
	target := predeploys.NativeAssetLiquidityAddr
	funding := &optypes.DepositTx{
		SourceHash: cgtV2FundingSource,
		From:       predeploys.LiquidityControllerAddr, To: &target,
		Mint: new(big.Int).Set(reserve), Value: reserve, Gas: cgtV2FundingGas,
		Data: crypto.Keccak256([]byte("deposit()"))[:4],
	}
	raw, err := funding.MarshalBinary()
	if err != nil {
		return nil, 0, err
	}
	gas, err := cgtV2BundleGas(bundle)
	return append(txs, raw), gas, err
}

var cgtV2GroupSources = func() map[common.Hash]struct{} {
	sources := map[common.Hash]struct{}{cgtV2FundingSource: {}}
	for i, intent := range cgtV2Intents {
		qualified := fmt.Sprintf("Cgtv2 %d: %s", i, intent)
		sources[(&UpgradeDepositSource{Intent: qualified}).SourceHash()] = struct{}{}
	}
	return sources
}()

func containsCgtV2Group(txs []hexutil.Bytes) bool {
	for _, raw := range txs {
		if len(raw) == 0 || raw[0] != optypes.DepositTxType {
			continue
		}
		tx, err := optypes.UnmarshalDepositTx(raw)
		if err != nil {
			continue
		}
		if _, ok := cgtV2GroupSources[tx.SourceHash]; ok {
			return true
		}
	}
	return false
}
