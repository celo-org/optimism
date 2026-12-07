// check-cgtv2 verifies initial CGTv2 activation without submitting transactions.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"time"

	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

type options struct {
	l1, l2, verifier              string
	rollup, genesis, bundle       string
	bridge, supply, l1Tx, rethLog string
	start                         uint64
	timeout                       time.Duration
}

type checker struct {
	l1, l2, verifier *rpc.Client
	config           rollup.Config
	chainConfig      *params.ChainConfig
	bundle           []byte
	bridge           common.Address
	supply           *big.Int
}

type block struct {
	Number                hexutil.Uint64
	Hash                  common.Hash
	ParentHash            common.Hash
	StateRoot             common.Hash
	ReceiptsRoot          common.Hash
	Timestamp             hexutil.Uint64
	GasLimit              hexutil.Uint64
	BaseFeePerGas         *hexutil.Big
	MixHash               common.Hash
	Miner                 common.Address
	ParentBeaconBlockRoot *common.Hash
	Transactions          []json.RawMessage
}

func (b *block) numberTag() string { return hexutil.EncodeUint64(uint64(b.Number)) }
func (b *block) stateTag() rpc.BlockNumberOrHash {
	return rpc.BlockNumberOrHashWithHash(b.Hash, true)
}

func main() {
	log.SetFlags(0)
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Println("Usage: check-cgtv2 <preflight|success|fallback> [flags]")
		return nil
	}
	mode := args[0]
	if mode != "preflight" && mode != "success" && mode != "fallback" {
		return fmt.Errorf("unknown command %q", mode)
	}
	var opts options
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	flags.StringVar(&opts.l1, "l1", os.Getenv("CHECK_CGTV2_L1"), "L1 execution RPC")
	flags.StringVar(&opts.l2, "l2", os.Getenv("CHECK_CGTV2_L2"), "L2 sequencer execution RPC")
	flags.StringVar(&opts.verifier, "verifier", os.Getenv("CHECK_CGTV2_VERIFIER"), "Independent L2 verifier execution RPC")
	flags.StringVar(&opts.rollup, "rollup", "", "Network rollup configuration JSON")
	flags.StringVar(&opts.genesis, "l2-genesis", "", "L2 genesis JSON with the deployed execution fork schedule")
	flags.StringVar(&opts.bundle, "bundle", "", "Initial CGTv2 NUT bundle JSON from the client release")
	flags.StringVar(&opts.bridge, "l1-bridge", "", "CeloGasBridgeL1 proxy")
	flags.StringVar(&opts.supply, "total-supply", derive.CgtV2TotalSupply, "Protocol total supply in wei")
	flags.DurationVar(&opts.timeout, "timeout", 3*time.Minute, "Read and simulation timeout")
	if mode != "preflight" {
		flags.StringVar(&opts.l1Tx, "l1-tx", "", "L1 migration transaction hash")
		flags.Uint64Var(&opts.start, "start-l2", 0, "Lower bound for the L2 search, defaults to rollup genesis")
	}
	if mode == "fallback" {
		flags.StringVar(&opts.rethLog, "reth-log", "", "Optional sequencer celo-reth log to verify the failed attempt")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || opts.l1 == "" || opts.l2 == "" || opts.rollup == "" || opts.genesis == "" || opts.bundle == "" || !common.IsHexAddress(opts.bridge) {
		return fmt.Errorf("provide --l1, --l2, --rollup, --l2-genesis, --bundle and --l1-bridge")
	}

	c, err := loadChecker(opts)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
	defer cancel()
	c.l1, err = connect(ctx, opts.l1, c.config.L1ChainID, "L1")
	if err != nil {
		return err
	}
	defer c.l1.Close()
	c.l2, err = connect(ctx, opts.l2, c.config.L2ChainID, "L2")
	if err != nil {
		return err
	}
	defer c.l2.Close()
	if opts.verifier != "" {
		c.verifier, err = connect(ctx, opts.verifier, c.config.L2ChainID, "VERIFIER")
		if err != nil {
			return err
		}
		defer c.verifier.Close()
	}
	if mode == "preflight" {
		return c.preflight(ctx)
	}

	var tx common.Hash
	if err := tx.UnmarshalText([]byte(opts.l1Tx)); err != nil {
		return fmt.Errorf("--l1-tx: %w", err)
	}
	return c.checkActivation(ctx, tx, max(opts.start, c.config.Genesis.L2.Number), mode == "fallback", opts.rethLog)
}

func loadChecker(opts options) (*checker, error) {
	c := &checker{bridge: common.HexToAddress(opts.bridge)}
	var ok bool
	c.supply, ok = new(big.Int).SetString(opts.supply, 10)
	if !ok || c.supply.Sign() <= 0 || c.supply.BitLen() > 256 || c.bridge == (common.Address{}) {
		return nil, fmt.Errorf("invalid total supply or L1 bridge address")
	}
	rollupData, err := os.ReadFile(opts.rollup)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rollupData, &c.config); err != nil {
		return nil, fmt.Errorf("decode rollup configuration: %w", err)
	}
	genesis, err := os.ReadFile(opts.genesis)
	if err != nil {
		return nil, err
	}
	var execution struct{ Config *params.ChainConfig }
	if err := json.Unmarshal(genesis, &execution); err != nil {
		return nil, fmt.Errorf("decode L2 genesis: %w", err)
	}
	c.chainConfig = execution.Config
	if c.config.L1ChainID == nil || c.config.L2ChainID == nil || c.config.BlockTime == 0 || c.config.L1SystemConfigAddress == (common.Address{}) ||
		c.config.DepositContractAddress == (common.Address{}) || c.chainConfig == nil || c.chainConfig.Optimism == nil ||
		c.chainConfig.ChainID == nil || c.chainConfig.ChainID.Cmp(c.config.L2ChainID) != 0 {
		return nil, fmt.Errorf("invalid rollup and execution configuration for the same OP Stack chain")
	}
	c.bundle, err = os.ReadFile(opts.bundle)
	if err != nil {
		return nil, err
	}
	if err := c.checkCompiledActivationProfile(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *checker) checkCompiledActivationProfile() error {
	profile, err := derive.CgtV2ProfileForChain(c.config.L2ChainID)
	if err != nil {
		return err
	}
	if profile == nil {
		fmt.Fprintf(os.Stderr, "Warning: op-node activation profile was not checked for chain %s (no resolved profile in this build).\n", c.config.L2ChainID)
		return nil
	}
	if c.bridge != profile.Bridge {
		return fmt.Errorf("L1 bridge %s differs from the compiled CGTv2 profile's %s", c.bridge, profile.Bridge)
	}
	if c.supply.String() != profile.TotalSupply {
		return fmt.Errorf("total supply %s differs from the compiled CGTv2 profile's %s", c.supply, profile.TotalSupply)
	}
	// Use zero reserve so the comparison depends only on the static deposits.
	txs, _, err := derive.CgtV2UpgradeTransactionsFromBundle(c.bundle, c.supply, c.supply)
	if err != nil {
		return fmt.Errorf("read supplied CGTv2 bundle: %w", err)
	}
	have, err := staticBundleHash(txs[:len(txs)-1])
	if err != nil {
		return err
	}
	want, err := staticBundleHash(profile.StaticDeposits)
	if err != nil {
		return err
	}
	if have != want {
		return fmt.Errorf("bundle hash %s differs from the compiled CGTv2 profile's %s", have, want)
	}
	return nil
}

func connect(ctx context.Context, url string, chainID *big.Int, role string) (*rpc.Client, error) {
	token := os.Getenv("CHECK_CGTV2_" + role + "_TOKEN")
	if token == "" {
		token = os.Getenv("CHECK_CGTV2_RPC_TOKEN")
	}
	var options []rpc.ClientOption
	if token != "" {
		options = append(options, rpc.WithHeader("Authorization", "Bearer "+token))
	}
	client, err := rpc.DialOptions(ctx, url, options...)
	if err != nil {
		return nil, fmt.Errorf("%s RPC: %w", role, err)
	}
	id, err := readRPC[hexutil.Big](ctx, client, "eth_chainId")
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("%s RPC: %w", role, err)
	}
	if (*big.Int)(&id).Cmp(chainID) != 0 {
		client.Close()
		return nil, fmt.Errorf("%s RPC has chain ID %s, expected %s", role, (*big.Int)(&id), chainID)
	}
	return client, nil
}

func readRPC[T any](ctx context.Context, client *rpc.Client, method string, args ...any) (T, error) {
	var out T
	if err := client.CallContext(ctx, &out, method, args...); err != nil {
		return out, fmt.Errorf("%s: %w", method, err)
	}
	return out, nil
}

func getBlock(ctx context.Context, client *rpc.Client, tag string, full bool) (*block, error) {
	out, err := readRPC[*block](ctx, client, "eth_getBlockByNumber", tag, full)
	if err == nil && out == nil {
		err = fmt.Errorf("block %s not available", tag)
	}
	return out, err
}
