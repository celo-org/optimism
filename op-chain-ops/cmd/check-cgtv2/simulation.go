package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum-optimism/optimism/op-chain-ops/script/forking"
	"github.com/ethereum-optimism/optimism/op-core/predeploys"
	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

var (
	cgtFlagSlot             = common.HexToHash("0xd2ff82c9b477ff6a09f530b1c627ffb4b0b81e2ae2ba427f824162e8dad020aa")
	implementationSlot      = common.HexToHash("0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc")
	feeVaultInitializerSlot = common.HexToHash("0xf0c57e16840df040f15088dc2f81fe391c3923bec73e23a9662efc9c229c6a00")
	upgradeTo               = selector("upgradeTo(address)")
	upgradeToAndCall        = selector("upgradeToAndCall(address,bytes)")
	transferOwnership       = selector("transferOwnership(address)")
)

func selector(signature string) []byte { return crypto.Keccak256([]byte(signature))[:4] }

type deployment struct{ sender, address common.Address }
type proxyUpgrade struct{ proxy, implementation common.Address }

type upgradePlan struct {
	transactions []hexutil.Bytes
	gasAllowance uint64
	deployments  []deployment
	proxies      []proxyUpgrade
	owner        common.Address
	reserve      *big.Int
}

func (c *checker) upgradePlan(amount *big.Int, bridge common.Address) (*upgradePlan, error) {
	transactions, gas, err := derive.CgtV2UpgradeTransactionsFromBundle(c.bundle, c.supply, amount)
	if err != nil {
		return nil, err
	}
	p := &upgradePlan{transactions: transactions, gasAllowance: gas, reserve: new(big.Int).Sub(c.supply, amount)}
	for i, raw := range transactions {
		tx, err := optypes.UnmarshalDepositTx(raw)
		if err != nil {
			return nil, fmt.Errorf("decode upgrade step %d: %w", i, err)
		}
		if tx.To == nil {
			p.deployments = append(p.deployments, deployment{tx.From, crypto.CreateAddress(tx.From, 0)})
			continue
		}
		if len(tx.Data) >= 36 && (bytes.HasPrefix(tx.Data, upgradeTo) || bytes.HasPrefix(tx.Data, upgradeToAndCall)) {
			p.proxies = append(p.proxies, proxyUpgrade{*tx.To, common.BytesToAddress(tx.Data[4:36])})
		}
		if *tx.To == predeploys.LiquidityControllerAddr && len(tx.Data) == 36 && bytes.HasPrefix(tx.Data, transferOwnership) {
			p.owner = common.BytesToAddress(tx.Data[4:36])
		}
	}
	proxies := []common.Address{
		predeploys.L1BlockAddr, predeploys.L2ToL1MessagePasserAddr, predeploys.NativeAssetLiquidityAddr,
		predeploys.LiquidityControllerAddr, bridge, predeploys.SequencerFeeVaultAddr, predeploys.L2CrossDomainMessengerAddr,
	}
	if len(p.deployments) != len(proxies) || len(p.proxies) != len(proxies) || p.owner == (common.Address{}) {
		return nil, errors.New("invalid CGTv2 deployment, proxy upgrade, or ownership sequence")
	}
	created := make(map[common.Address]struct{}, len(proxies))
	for i, proxy := range proxies {
		deployment := p.deployments[i]
		if _, exists := created[deployment.address]; exists {
			return nil, fmt.Errorf("repeated CREATE destination %s", deployment.address)
		}
		created[deployment.address] = struct{}{}
		if p.proxies[i].proxy != proxy || p.proxies[i].implementation != deployment.address {
			return nil, fmt.Errorf("proxy upgrade %d does not use its expected predeploy and CREATE implementation", i)
		}
	}
	return p, nil
}

type simulation struct {
	state      *state.StateDB
	evm        *vm.EVM
	gas        *core.GasPool
	historyErr error
}

func (c *checker) newSimulation(ctx context.Context, parent, next *block) (*simulation, func(), error) {
	source, err := forking.RPCSourceByNumber("L2 parent", c.l2, uint64(parent.Number))
	if err != nil {
		source.Close()
		return nil, nil, err
	}
	if source.BlockHash() != parent.Hash || source.StateRoot() != parent.StateRoot {
		source.Close()
		return nil, nil, errors.New("L2 parent changed while opening fork state")
	}
	db, err := state.New(source.StateRoot(), forking.NewForkDB(source))
	if err != nil {
		source.Close()
		return nil, nil, err
	}
	s := &simulation{state: db, gas: core.NewGasPool(uint64(next.GasLimit))}
	baseFee := big.NewInt(0)
	if next.BaseFeePerGas != nil {
		baseFee = (*big.Int)(next.BaseFeePerGas)
	}
	blockContext := vm.BlockContext{
		CanTransfer: core.CanTransfer, Transfer: core.Transfer,
		GetHash: func(number uint64) common.Hash {
			if number == uint64(parent.Number) {
				return parent.Hash
			}
			old, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(number), false)
			if err != nil {
				s.historyErr = err
				return common.Hash{}
			}
			return old.Hash
		},
		Coinbase: next.Miner, Time: uint64(next.Timestamp), GasLimit: uint64(next.GasLimit),
		BlockNumber: new(big.Int).SetUint64(uint64(next.Number)), Difficulty: big.NewInt(0),
		BaseFee: baseFee, Random: &next.MixHash, BlobBaseFee: big.NewInt(1),
	}
	s.evm = vm.NewEVM(blockContext, db, c.chainConfig, vm.Config{})
	if next.ParentBeaconBlockRoot != nil {
		core.ProcessBeaconBlockRoot(*next.ParentBeaconBlockRoot, s.evm)
	}
	if c.chainConfig.IsPrague(blockContext.BlockNumber, blockContext.Time) {
		core.ProcessParentBlockHash(parent.Hash, s.evm)
	}
	if err := db.Error(); err != nil {
		source.Close()
		return nil, nil, fmt.Errorf("block system calls: %w", err)
	}
	stop := context.AfterFunc(ctx, source.Close)
	return s, func() {
		stop()
		source.Close()
	}, nil
}

func (s *simulation) applyDeposit(raw hexutil.Bytes, requireSuccess bool) (uint64, error) {
	tx, err := optypes.UnmarshalDepositTx(raw)
	if err != nil {
		return 0, err
	}
	zero := big.NewInt(0)
	result, err := core.ApplyMessage(s.evm, &core.Message{
		From: tx.From, To: tx.To, Value: tx.Value, GasLimit: tx.Gas, Data: tx.Data,
		GasPrice: zero, GasFeeCap: zero, GasTipCap: zero,
		IsDepositTx: true, IsSystemTx: tx.IsSystemTransaction, Mint: tx.Mint,
	}, s.gas)
	if err := errors.Join(err, s.state.Error(), s.historyErr); err != nil {
		return 0, err
	}
	if requireSuccess && result.Failed() {
		if reason, err := abi.UnpackRevert(result.Revert()); err == nil {
			return 0, fmt.Errorf("%w: %s", result.Err, reason)
		}
		return 0, fmt.Errorf("%w (return data %x)", result.Err, result.ReturnData)
	}
	s.state.Finalise(true)
	return result.UsedGas, nil
}

type readKind uint8

const (
	readStorage readKind = iota
	readCode
	readBalance
	readCall
	readNonce
)

type stateCheck struct {
	name    string
	address common.Address
	kind    readKind
	slot    common.Hash
	data    []byte
}

func getter(address common.Address, signature string, args ...common.Hash) stateCheck {
	data := selector(signature)
	for _, arg := range args {
		data = append(data, arg.Bytes()...)
	}
	return stateCheck{name: signature, address: address, kind: readCall, data: data}
}

func addrWord(address common.Address) common.Hash { return common.BytesToHash(address.Bytes()) }

func (s *simulation) read(check stateCheck) ([]byte, error) {
	var result []byte
	var err error
	switch check.kind {
	case readStorage:
		result = s.state.GetState(check.address, check.slot).Bytes()
	case readCode:
		result = s.state.GetCode(check.address)
	case readBalance:
		result = s.state.GetBalance(check.address).Bytes()
	case readNonce:
		result = new(big.Int).SetUint64(s.state.GetNonce(check.address)).Bytes()
	case readCall:
		snap := s.state.Snapshot()
		result, _, err = s.evm.StaticCall(common.Address{}, check.address, check.data, 500_000)
		s.state.RevertToSnapshot(snap)
	}
	return result, errors.Join(err, s.state.Error(), s.historyErr)
}

func legacyChecks() []stateCheck {
	vault := predeploys.SequencerFeeVaultAddr
	return []stateCheck{
		{name: "fee vault balance", address: vault, kind: readBalance},
		getter(vault, "recipient()"),
		getter(vault, "minWithdrawalAmount()"),
		getter(vault, "withdrawalNetwork()"),
		getter(vault, "totalProcessed()"),
		getter(predeploys.L2CrossDomainMessengerAddr, "otherMessenger()"),
	}
}

func migrationChecks(p *upgradePlan, bridge common.Address) []stateCheck {
	checks := []stateCheck{
		{name: "CGTv2 flag", address: predeploys.L1BlockAddr, kind: readStorage, slot: cgtFlagSlot},
		{name: "reserve balance", address: predeploys.NativeAssetLiquidityAddr, kind: readBalance},
		{name: "controller balance", address: predeploys.LiquidityControllerAddr, kind: readBalance},
		{name: "controller initializer", address: predeploys.LiquidityControllerAddr, kind: readStorage},
		{name: "bridge initializer", address: bridge, kind: readStorage},
		{name: "fee vault initializer", address: predeploys.SequencerFeeVaultAddr, kind: readStorage, slot: feeVaultInitializerSlot},
	}
	for _, upgrade := range p.proxies {
		checks = append(checks, stateCheck{name: "proxy implementation", address: upgrade.proxy, slot: implementationSlot, kind: readStorage})
	}
	for _, creation := range p.deployments {
		checks = append(checks,
			stateCheck{name: "implementation bytecode", address: creation.address, kind: readCode},
			stateCheck{name: "deployment nonce", address: creation.sender, kind: readNonce},
		)
	}
	return checks
}

func (s *simulation) capture(checks []stateCheck) ([][]byte, error) {
	values := make([][]byte, len(checks))
	for i, check := range checks {
		value, err := s.read(check)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", check.name, check.address, err)
		}
		if check.kind == readCall && len(value) == 0 {
			return nil, fmt.Errorf("%s at %s returned no data", check.name, check.address)
		}
		values[i] = bytes.Clone(value)
	}
	return values, nil
}

func (s *simulation) executeUpgrade(p *upgradePlan, l1Bridge common.Address, bridge bridgeConfig) ([]stateCheck, error) {
	flag := s.state.GetState(predeploys.L1BlockAddr, cgtFlagSlot)
	if flag != (common.Hash{}) {
		return nil, fmt.Errorf("CGTv2 flag is already set to %s", flag)
	}
	for _, dep := range p.deployments {
		if nonce := s.state.GetNonce(dep.sender); nonce != 0 {
			return nil, fmt.Errorf("deployment account %s has nonce %d, expected zero", dep.sender, nonce)
		}
		if s.state.GetNonce(dep.address) != 0 || len(s.state.GetCode(dep.address)) != 0 {
			return nil, fmt.Errorf("implementation address %s already has a nonce or code", dep.address)
		}
	}
	preserved := legacyChecks()
	before, err := s.capture(preserved)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(before[len(before)-1], addrWord(bridge.messenger).Bytes()) {
		return nil, errors.New("legacy L2 messenger does not point to the L1 bridge messenger")
	}
	reserve := predeploys.NativeAssetLiquidityAddr
	controller := predeploys.LiquidityControllerAddr
	reserveBefore := s.state.GetBalance(reserve).ToBig()
	controllerBefore := s.state.GetBalance(controller).ToBig()
	for i, raw := range p.transactions {
		gas, err := s.applyDeposit(raw, true)
		if err != nil {
			return nil, fmt.Errorf("upgrade deposit %d: %w", i, err)
		}
		fmt.Printf("Upgrade deposit %d used %d gas\n", i, gas)
	}

	if s.state.GetState(predeploys.L1BlockAddr, cgtFlagSlot) != common.BigToHash(big.NewInt(1)) {
		return nil, errors.New("CGTv2 completion flag was not set")
	}
	for _, dep := range p.deployments {
		if len(s.state.GetCode(dep.address)) == 0 {
			return nil, fmt.Errorf("missing deployed bytecode at %s", dep.address)
		}
	}
	for _, upgrade := range p.proxies {
		if s.state.GetState(upgrade.proxy, implementationSlot) != addrWord(upgrade.implementation) ||
			len(s.state.GetCode(upgrade.implementation)) == 0 {
			return nil, fmt.Errorf("unexpected implementation at proxy %s", upgrade.proxy)
		}
	}
	if s.state.GetBalance(reserve).ToBig().Cmp(new(big.Int).Add(reserveBefore, p.reserve)) != 0 ||
		s.state.GetBalance(controller).ToBig().Cmp(controllerBefore) != 0 {
		return nil, errors.New("reserve or liquidity controller balance does not match the funding deposit")
	}
	after, err := s.capture(preserved)
	if err != nil {
		return nil, err
	}
	for i := range before {
		if !bytes.Equal(before[i], after[i]) {
			return nil, fmt.Errorf("upgrade changed legacy %s", preserved[i].name)
		}
	}

	l2Bridge := bridge.l2Bridge
	checks := []stateCheck{
		getter(predeploys.L1BlockAddr, "isCustomGasToken()"),
		getter(l2Bridge, "otherBridge()"),
		getter(l2Bridge, "celoTokenL1()"),
		getter(l2Bridge, "messenger()"),
		getter(controller, "owner()"),
		getter(controller, "minters(address)", addrWord(l2Bridge)),
	}
	one := common.BigToHash(big.NewInt(1))
	expected := []common.Hash{one, addrWord(l1Bridge), addrWord(bridge.token), addrWord(predeploys.L2CrossDomainMessengerAddr), addrWord(p.owner), one}
	values, err := s.capture(checks)
	if err != nil {
		return nil, err
	}
	for i, value := range values {
		if !bytes.Equal(value, expected[i].Bytes()) {
			return nil, fmt.Errorf("unexpected %s at %s", checks[i].name, checks[i].address)
		}
	}
	metadata := []stateCheck{getter(controller, "gasPayingTokenName()"), getter(controller, "gasPayingTokenSymbol()")}
	stringType, err := abi.NewType("string", "", nil)
	if err != nil {
		return nil, err
	}
	stringsABI := abi.Arguments{{Type: stringType}}
	outputs, err := s.capture(metadata)
	if err != nil {
		return nil, err
	}
	for i, output := range outputs {
		values, err := stringsABI.Unpack(output)
		if err != nil || len(values) != 1 || values[0] == "" {
			return nil, fmt.Errorf("missing token metadata from %s", metadata[i].name)
		}
	}
	checks = append(checks, metadata...)
	return append(append(migrationChecks(p, l2Bridge), preserved...), checks...), s.state.Error()
}

// The fork DB cannot see collisions involving storage-only accounts. Read
// the destination storage roots before simulation, just after sampling head
// because some execution RPCs only serve proofs for the latest block.
func (c *checker) deploymentParent(ctx context.Context, p *upgradePlan) (*block, error) {
	for attempt := 0; attempt < 5; attempt++ {
		parent, err := getBlock(ctx, c.l2, "latest", false)
		if err != nil {
			return nil, err
		}
		proofs := make([]struct{ StorageHash common.Hash }, len(p.deployments))
		batch := make([]rpc.BatchElem, len(proofs))
		for i, dep := range p.deployments {
			batch[i] = rpc.BatchElem{
				Method: "eth_getProof", Args: []any{dep.address, []common.Hash{}, parent.numberTag()}, Result: &proofs[i],
			}
		}
		if err := c.l2.BatchCallContext(ctx, batch); err != nil {
			return nil, fmt.Errorf("read CREATE destination proofs: %w", err)
		}
		var headAdvanced bool
		for i, item := range batch {
			if item.Error != nil {
				if strings.Contains(item.Error.Error(), "exceeds maximum proof window") {
					headAdvanced = true
					continue
				}
				return nil, fmt.Errorf("check CREATE destination %s: %w", p.deployments[i].address, item.Error)
			}
			if proofs[i].StorageHash != types.EmptyRootHash {
				return nil, fmt.Errorf("CREATE destination %s does not have an empty storage root", p.deployments[i].address)
			}
		}
		if !headAdvanced {
			return parent, nil
		}
	}
	return nil, errors.New("L2 head advanced before the RPC could return the deployment proofs")
}
