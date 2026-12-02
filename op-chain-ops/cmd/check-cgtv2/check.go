package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum-optimism/optimism/op-core/predeploys"
	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/bigs"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
)

type bridgeConfig struct {
	messenger common.Address
	token     common.Address
	l2Bridge  common.Address
	gasLimit  uint64
}

func rpcState(ctx context.Context, client *rpc.Client, at *block, check stateCheck) ([]byte, error) {
	tag := at.stateTag()
	switch check.kind {
	case readStorage:
		data, err := readRPC[common.Hash](ctx, client, "eth_getStorageAt", check.address, check.slot, tag)
		return data.Bytes(), err
	case readCode:
		return readRPC[hexutil.Bytes](ctx, client, "eth_getCode", check.address, tag)
	case readBalance:
		data, err := readRPC[hexutil.Big](ctx, client, "eth_getBalance", check.address, tag)
		return (*big.Int)(&data).Bytes(), err
	case readNonce:
		data, err := readRPC[hexutil.Uint64](ctx, client, "eth_getTransactionCount", check.address, tag)
		return new(big.Int).SetUint64(uint64(data)).Bytes(), err
	case readCall:
		call := map[string]any{"to": check.address, "data": hexutil.Bytes(check.data)}
		return readRPC[hexutil.Bytes](ctx, client, "eth_call", call, tag)
	default:
		return nil, errors.New("unknown state check")
	}
}

func l1Word(ctx context.Context, client *rpc.Client, at *block, check stateCheck) (common.Hash, error) {
	raw, err := rpcState(ctx, client, at, check)
	if err != nil {
		return common.Hash{}, fmt.Errorf("%s at %s: %w", check.name, check.address, err)
	}
	if len(raw) != 32 {
		return common.Hash{}, fmt.Errorf("%s at %s returned %d bytes, expected 32", check.name, check.address, len(raw))
	}
	return common.BytesToHash(raw), nil
}

func (c *checker) bridgeAt(ctx context.Context, at *block) (bridgeConfig, error) {
	var bridge bridgeConfig
	system, err := l1Word(ctx, c.l1, at, getter(c.bridge, "systemConfig()"))
	if err != nil {
		return bridge, err
	}
	if system != addrWord(c.config.L1SystemConfigAddress) {
		return bridge, errors.New("L1 bridge uses a different SystemConfig")
	}
	portal, err := l1Word(ctx, c.l1, at, getter(c.config.L1SystemConfigAddress, "optimismPortal()"))
	if err != nil {
		return bridge, err
	}
	if portal != addrWord(c.config.DepositContractAddress) {
		return bridge, errors.New("SystemConfig uses a different Portal")
	}
	token, err := l1Word(ctx, c.l1, at, getter(c.bridge, "celoTokenL1()"))
	if err != nil {
		return bridge, err
	}
	peer, err := l1Word(ctx, c.l1, at, getter(c.bridge, "otherBridge()"))
	if err != nil {
		return bridge, err
	}
	bridge.token, bridge.l2Bridge = common.BytesToAddress(token.Bytes()), common.BytesToAddress(peer.Bytes())
	if bridge.token == (common.Address{}) || bridge.l2Bridge == (common.Address{}) {
		return bridge, errors.New("L1 bridge token or L2 peer is unset")
	}
	messenger, err := l1Word(ctx, c.l1, at, getter(c.bridge, "messenger()"))
	if err != nil {
		return bridge, err
	}
	bridge.messenger = common.BytesToAddress(messenger.Bytes())
	if bridge.messenger == (common.Address{}) {
		return bridge, errors.New("L1 bridge messenger is unset")
	}
	bridge.gasLimit, err = c.gasLimitAt(ctx, at)
	return bridge, err
}

func (c *checker) gasLimitAt(ctx context.Context, at *block) (uint64, error) {
	raw, err := l1Word(ctx, c.l1, at, getter(c.config.L1SystemConfigAddress, "gasLimit()"))
	if err != nil {
		return 0, err
	}
	gas := raw.Big()
	if !gas.IsUint64() || gas.Sign() == 0 {
		return 0, errors.New("invalid SystemConfig gas limit")
	}
	return bigs.Uint64Strict(gas), nil
}

func (c *checker) preflight(ctx context.Context) error {
	l1, err := getBlock(ctx, c.l1, "latest", false)
	if err != nil {
		return err
	}
	bridge, err := c.bridgeAt(ctx, l1)
	if err != nil {
		return err
	}
	seeded, err := l1Word(ctx, c.l1, l1, getter(c.bridge, "escrowSeeded()"))
	if err != nil {
		return err
	}
	if seeded != (common.Hash{}) {
		return errors.New("escrowSeeded is already set on L1")
	}
	fmt.Println("L1 escrowSeeded=false")
	if paused, err := l1Word(ctx, c.l1, l1, getter(c.bridge, "paused()")); err == nil {
		fmt.Printf("L1 bridge paused=%t at snapshot, seedEscrow requires pause at execution\n", paused != (common.Hash{}))
	} else {
		fmt.Println("L1 pause getter unavailable at snapshot, seedEscrow requires pause at execution")
	}
	amount, err := l1Word(ctx, c.l1, l1, getter(bridge.token, "balanceOf(address)", addrWord(c.config.DepositContractAddress)))
	if err != nil {
		return err
	}
	plan, err := c.upgradePlan(amount.Big(), bridge.l2Bridge)
	if err != nil {
		return err
	}
	static, err := rlp.EncodeToBytes(plan.transactions[:len(plan.transactions)-1])
	if err != nil {
		return err
	}
	fmt.Printf("Static bundle hash %s\n", crypto.Keccak256Hash(static))
	if plan.gasAllowance > ^uint64(0)-bridge.gasLimit {
		return errors.New("activation block gas limit overflows")
	}
	parent, err := c.deploymentParent(ctx, plan)
	if err != nil {
		return err
	}
	fullParent, err := getBlock(ctx, c.l2, parent.numberTag(), true)
	if err != nil {
		return err
	}
	if fullParent.Hash != parent.Hash {
		return errors.New("L2 parent changed during preflight")
	}
	info, _, err := c.l1Info(fullParent)
	if err != nil {
		return err
	}
	origin, err := getBlock(ctx, c.l1, hexutil.EncodeUint64(info.Number), false)
	if err != nil {
		return err
	}
	if origin.Hash != info.BlockHash {
		return errors.New("the L2 parent uses a different L1 chain")
	}
	safe, err := c.commonSafeHead(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("L1 snapshot %d %s, L2 parent %d %s, safe L2 %d\n", l1.Number, l1.Hash, parent.Number, parent.Hash, safe)
	next := *parent
	next.Number++
	next.Timestamp += hexutil.Uint64(c.config.BlockTime)
	next.GasLimit = hexutil.Uint64(bridge.gasLimit + plan.gasAllowance)
	next.ParentBeaconBlockRoot = nil
	sim, closeSimulation, err := c.newSimulation(ctx, parent, &next)
	if err != nil {
		return err
	}
	defer closeSimulation()
	checks, err := sim.executeUpgrade(plan, c.bridge, bridge)
	if err != nil {
		return err
	}
	if _, err := sim.capture(checks); err != nil {
		return err
	}
	for _, item := range []struct {
		client *rpc.Client
		anchor *block
	}{{c.l1, l1}, {c.l2, parent}} {
		canonical, err := getBlock(ctx, item.client, item.anchor.numberTag(), false)
		if err != nil {
			return err
		}
		if canonical.Hash != item.anchor.Hash {
			return errors.New("snapshot was reorged during preflight")
		}
	}
	fmt.Printf("PASS: %d deployment nonces are zero and %d upgrade deposits succeeded in local simulation\n", len(plan.deployments), len(plan.transactions))
	fmt.Printf("Estimated migrated amount %s wei, reserve seed %s wei, activation gas limit %d\n", amount.Big(), plan.reserve, next.GasLimit)
	return nil
}

func (c *checker) originReceipt(ctx context.Context, txHash common.Hash) (*block, types.Receipts, *big.Int, error) {
	receipt, err := readRPC[*types.Receipt](ctx, c.l1, "eth_getTransactionReceipt", txHash)
	if err != nil {
		return nil, nil, nil, err
	}
	if receipt == nil || receipt.BlockNumber == nil || receipt.Status != types.ReceiptStatusSuccessful {
		return nil, nil, nil, errors.New("expected a successful L1 migration receipt")
	}
	origin, err := getBlock(ctx, c.l1, hexutil.EncodeBig(receipt.BlockNumber), false)
	if err != nil {
		return nil, nil, nil, err
	}
	finalized, err := getBlock(ctx, c.l1, "finalized", false)
	if err != nil {
		return nil, nil, nil, err
	}
	if origin.Hash != receipt.BlockHash || origin.Number > finalized.Number {
		return nil, nil, nil, errors.New("migration transaction must be in a finalized L1 origin")
	}
	receipts, err := readRPC[types.Receipts](ctx, c.l1, "eth_getBlockReceipts", origin.numberTag())
	if err != nil {
		return nil, nil, nil, err
	}
	if len(receipts) != len(origin.Transactions) {
		return nil, nil, nil, errors.New("incomplete L1 origin receipts")
	}
	// Transaction and log index metadata is outside the receipt trie.
	logIndex := uint(0)
	for i, r := range receipts {
		var canonicalTx common.Hash
		if err := json.Unmarshal(origin.Transactions[i], &canonicalTx); err != nil {
			return nil, nil, nil, err
		}
		if r == nil || r.TxHash != canonicalTx || r.BlockHash != origin.Hash || r.TransactionIndex != uint(i) {
			return nil, nil, nil, errors.New("L1 receipt metadata does not match the origin")
		}
		for _, entry := range r.Logs {
			if entry == nil || entry.TxHash != canonicalTx || entry.BlockHash != origin.Hash || entry.Index != logIndex || entry.TxIndex != uint(i) {
				return nil, nil, nil, errors.New("L1 log metadata does not match the origin")
			}
			logIndex++
		}
	}

	if types.DeriveSha(receipts, trie.NewStackTrie(nil)) != origin.ReceiptsRoot {
		return nil, nil, nil, errors.New("L1 origin receipt root mismatch")
	}
	escrowTopic := crypto.Keccak256Hash([]byte("EscrowSeeded(address,uint256)"))
	var amount *big.Int
	for _, r := range receipts {
		if r.Status != types.ReceiptStatusSuccessful {
			continue
		}
		for _, entry := range r.Logs {
			if entry.Address == c.bridge && len(entry.Topics) > 0 && entry.Topics[0] == escrowTopic {
				if len(entry.Topics) != 2 || len(entry.Data) != 32 {
					return nil, nil, nil, errors.New("malformed EscrowSeeded event")
				}
				if entry.Topics[1] != addrWord(c.config.DepositContractAddress) {
					continue
				}
				if r.TxHash != txHash || amount != nil {
					return nil, nil, nil, errors.New("expected one Portal EscrowSeeded in the migration transaction")
				}
				amount = new(big.Int).SetBytes(entry.Data)
			}
		}
	}
	if amount == nil {
		return nil, nil, nil, errors.New("missing EscrowSeeded for the configured bridge and Portal")
	}
	return origin, receipts, amount, nil
}

func (c *checker) l1Info(b *block) (*derive.L1BlockInfo, hexutil.Bytes, error) {
	if len(b.Transactions) == 0 {
		return nil, nil, fmt.Errorf("block %d is missing L1-info", b.Number)
	}
	var tx struct {
		Hash       common.Hash
		SourceHash common.Hash
		Type       hexutil.Uint64
		From       common.Address
		To         *common.Address
		Mint       *hexutil.Big
		Value      hexutil.Big
		Gas        hexutil.Uint64
		IsSystemTx bool
		Input      hexutil.Bytes
	}
	if err := json.Unmarshal(b.Transactions[0], &tx); err != nil {
		return nil, nil, err
	}
	if tx.Type != optypes.DepositTxType || tx.From != derive.L1InfoDepositerAddress || tx.To == nil || *tx.To != predeploys.L1BlockAddr {
		return nil, nil, errors.New("first transaction is not an L1-info deposit")
	}
	info, err := derive.L1BlockInfoFromBytes(&c.config, uint64(b.Timestamp), tx.Input)
	if err != nil {
		return nil, nil, err
	}
	source := derive.L1InfoDepositSource{L1BlockHash: info.BlockHash, SeqNumber: info.SequenceNumber}
	deposit := &optypes.DepositTx{SourceHash: source.SourceHash(), From: tx.From, To: tx.To,
		Mint: (*big.Int)(tx.Mint), Value: (*big.Int)(&tx.Value), Gas: uint64(tx.Gas), IsSystemTransaction: tx.IsSystemTx, Data: tx.Input}
	raw, err := deposit.MarshalBinary()
	if err != nil {
		return nil, nil, err
	}
	if deposit.SourceHash != tx.SourceHash || crypto.Keccak256Hash(raw) != tx.Hash {
		return nil, nil, errors.New("invalid L1-info deposit hash")
	}
	return info, raw, nil
}

func checkPayload(hashes []common.Hash, expected []hexutil.Bytes) error {
	if len(hashes) != len(expected) {
		return fmt.Errorf("expected %d deposits, got %d transactions", len(expected), len(hashes))
	}
	for i, raw := range expected {
		if hashes[i] != crypto.Keccak256Hash(raw) {
			return fmt.Errorf("unexpected transaction at deposit position %d", i)
		}
	}
	return nil
}

func (c *checker) commonSafeHead(ctx context.Context) (uint64, error) {
	safe, err := getBlock(ctx, c.l2, "safe", false)
	if err != nil {
		return 0, err
	}
	head := uint64(safe.Number)
	if c.verifier != nil {
		verifierSafe, err := getBlock(ctx, c.verifier, "safe", false)
		if err != nil {
			return 0, err
		}
		head = min(head, uint64(verifierSafe.Number))
		left, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(head), false)
		if err != nil {
			return 0, err
		}
		right, err := getBlock(ctx, c.verifier, left.numberTag(), false)
		if err != nil {
			return 0, err
		}
		if left.Hash != right.Hash {
			return 0, errors.New("sequencer and verifier disagree on the safe chain")
		}
	}
	return head, nil
}

func (c *checker) activationBlock(ctx context.Context, origin *block, start uint64) (*block, uint64, error) {
	head, err := c.commonSafeHead(ctx)
	if err != nil {
		return nil, 0, err
	}
	if start >= head || head-start <= 1 {
		return nil, 0, errors.New("waiting for the safe chain to advance")
	}
	lo, hi := start+1, head
	for lo < hi {
		mid := lo + (hi-lo)/2
		b, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(mid), true)
		if err != nil {
			return nil, 0, err
		}
		info, _, err := c.l1Info(b)
		if err != nil {
			return nil, 0, err
		}
		if info.Number < uint64(origin.Number) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == head {
		return nil, 0, errors.New("waiting for the safe head to advance past activation")
	}
	b, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(lo), true)
	if err != nil {
		return nil, 0, err
	}
	info, _, err := c.l1Info(b)
	if err != nil {
		return nil, 0, err
	}
	if info.BlockHash != origin.Hash || info.Number != uint64(origin.Number) || info.SequenceNumber != 0 {
		return nil, 0, errors.New("first safe L2 block for the migration origin was not found")
	}
	return b, head, nil
}

func (c *checker) checkActivation(ctx context.Context, tx common.Hash, start uint64, fallback bool, engineLog string) error {
	origin, receipts, amount, err := c.originReceipt(ctx, tx)
	if err != nil {
		return err
	}
	bridge, err := c.bridgeAt(ctx, origin)
	if err != nil {
		return err
	}
	if err := c.checkL1Migration(ctx, origin, receipts, tx, bridge.token, amount); err != nil {
		return err
	}
	plan, err := c.upgradePlan(amount, bridge.l2Bridge)
	if err != nil {
		return err
	}
	b, safe, err := c.activationBlock(ctx, origin, start)
	if err != nil {
		return err
	}
	_, info, err := c.l1Info(b)
	if err != nil {
		return err
	}
	deposits, err := derive.DeriveDeposits(receipts, c.config.DepositContractAddress)
	if err != nil {
		return err
	}
	prefix := append([]hexutil.Bytes{info}, deposits...)
	expected := prefix
	gas := bridge.gasLimit
	if !fallback {
		expected = append(expected, plan.transactions...)
		if plan.gasAllowance > ^uint64(0)-gas {
			return errors.New("activation block gas limit overflows")
		}
		gas += plan.gasAllowance
	}
	hashes := make([]common.Hash, len(b.Transactions))
	for i, raw := range b.Transactions {
		var tx struct{ Hash common.Hash }
		if err := json.Unmarshal(raw, &tx); err != nil {
			return err
		}
		hashes[i] = tx.Hash
	}
	if err := checkPayload(hashes, expected); err != nil {
		return fmt.Errorf("L2 block %d: %w", b.Number, err)
	}
	if uint64(b.GasLimit) != gas {
		return fmt.Errorf("L2 gas limit %d, expected %d", b.GasLimit, gas)
	}
	result, err := readRPC[types.Receipts](ctx, c.l2, "eth_getBlockReceipts", b.numberTag())
	if err != nil {
		return err
	}
	if len(result) != len(hashes) || len(result) == 0 {
		return errors.New("missing activation receipts")
	}
	if result[0] == nil || result[0].Status != types.ReceiptStatusSuccessful || result[0].TxHash != hashes[0] || result[0].BlockHash != b.Hash {
		return errors.New("L1-info deposit did not succeed")
	}
	if !fallback {
		for i := len(prefix); i < len(result); i++ {
			if result[i] == nil || result[i].Status != types.ReceiptStatusSuccessful || result[i].BlockHash != b.Hash || result[i].TxHash != hashes[i] {
				return fmt.Errorf("upgrade deposit %d did not succeed in the activation block", i-len(prefix))
			}
		}
		if err := c.checkNextGasLimit(ctx, b); err != nil {
			return err
		}
	}
	parent, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(uint64(b.Number)-1), false)
	if err != nil {
		return err
	}
	if parent.Hash != b.ParentHash {
		return errors.New("L2 parent changed while checking activation")
	}
	if c.verifier != nil {
		verified, err := getBlock(ctx, c.verifier, b.numberTag(), false)
		if err != nil {
			return err
		}
		if verified.Hash != b.Hash {
			return errors.New("verifier disagrees on the activation block")
		}
	}
	sim, closeSimulation, err := c.newSimulation(ctx, parent, b)
	if err != nil {
		return err
	}
	defer closeSimulation()
	for i, tx := range prefix {
		if _, err := sim.applyDeposit(tx, i == 0); err != nil {
			return fmt.Errorf("replay origin deposit %d: %w", i, err)
		}
	}
	checks := append(migrationChecks(plan, bridge.l2Bridge), legacyChecks()...)
	if fallback {
		if sim.state.GetState(predeploys.L1BlockAddr, cgtFlagSlot) != (common.Hash{}) {
			return errors.New("initial fallback must have an inactive CGTv2 flag")
		}
	} else {
		checks, err = sim.executeUpgrade(plan, c.bridge, bridge)
		if err != nil {
			return err
		}
	}
	values, err := sim.capture(checks)
	if err != nil {
		return err
	}
	for i, check := range checks {
		actual, err := rpcState(ctx, c.l2, b, check)
		if err != nil {
			return err
		}
		if !bytes.Equal(actual, values[i]) {
			return fmt.Errorf("unexpected %s at %s in L2 block %d", check.name, check.address, b.Number)
		}
	}
	if fallback {
		fmt.Printf("RPC checks matched the fallback block with parent %s\n", b.ParentHash)
		if err := checkFailureLog(engineLog, b.ParentHash); err != nil {
			return err
		}
	}
	fmt.Printf("PASS: finalized L1 migration %d and L2 block %d %s, %d origin deposits in order\n", origin.Number, b.Number, b.Hash, len(deposits))
	if fallback {
		fmt.Println("Fallback block has the expected deposit-only state and normal gas limit")
	} else {
		fmt.Printf("CGTv2 active, reserve funded by %s wei and next block restored normal gas\n", plan.reserve)
	}
	scope := "Sequencer"
	if c.verifier != nil {
		scope = "Sequencer and verifier"
	}
	fmt.Printf("%s confirmed safe chain through L2 %d\n", scope, safe)
	return nil
}

func (c *checker) checkL1Migration(ctx context.Context, origin *block, receipts types.Receipts, tx common.Hash, token common.Address, amount *big.Int) error {
	if origin.Number == 0 {
		return errors.New("expected a Portal migration after genesis")
	}
	previous, err := getBlock(ctx, c.l1, hexutil.EncodeUint64(uint64(origin.Number)-1), false)
	if err != nil {
		return err
	}
	if previous.Hash != origin.ParentHash {
		return errors.New("L1 migration origin changed")
	}
	portal := stateCheck{name: "Portal implementation", address: c.config.DepositContractAddress, kind: readStorage, slot: implementationSlot}
	oldPortal, err := l1Word(ctx, c.l1, previous, portal)
	if err != nil {
		return err
	}
	newPortal, err := l1Word(ctx, c.l1, origin, portal)
	if err != nil {
		return err
	}
	if newPortal == (common.Hash{}) || newPortal == oldPortal {
		return errors.New("L1 Portal implementation was not upgraded in the migration origin")
	}
	code, err := rpcState(ctx, c.l1, origin, stateCheck{address: common.BytesToAddress(newPortal.Bytes()), kind: readCode})
	if err != nil {
		return err
	}
	if len(code) == 0 {
		return errors.New("upgraded L1 Portal implementation has no code")
	}
	one := common.BigToHash(big.NewInt(1))
	for _, check := range []struct {
		query    stateCheck
		expected common.Hash
	}{
		{getter(c.bridge, "escrowSeeded()"), one},
		{getter(c.bridge, "paused()"), one},
		{getter(c.config.L1SystemConfigAddress, "isCustomGasToken()"), one},
		{getter(c.bridge, "migratedAmount()"), common.BigToHash(amount)},
		{getter(c.bridge, "deposits(address,address)", addrWord(token), common.Hash{}), common.BigToHash(amount)},
	} {
		actual, err := l1Word(ctx, c.l1, origin, check.query)
		if err != nil {
			return err
		}
		if actual != check.expected {
			return fmt.Errorf("unexpected L1 %s at migration origin", check.query.name)
		}
	}
	balance, err := l1Word(ctx, c.l1, origin, getter(token, "balanceOf(address)", addrWord(c.bridge)))
	if err != nil {
		return err
	}
	if balance.Big().Cmp(amount) < 0 {
		return errors.New("L1 bridge CELO balance is below migrated amount")
	}
	portalBalance, err := l1Word(ctx, c.l1, origin, getter(token, "balanceOf(address)", addrWord(portal.address)))
	if err != nil {
		return err
	}
	if err := checkPortalDrain(receipts, tx, token, portal.address, c.bridge, amount, portalBalance.Big()); err != nil {
		return err
	}
	fmt.Printf("L1 legacy Portal drained in the migration transaction (block-end balance %s wei)\n", portalBalance.Big())
	return nil
}

func checkPortalDrain(receipts types.Receipts, tx common.Hash, token, portal, bridge common.Address, amount, blockEndBalance *big.Int) error {
	transferTopic := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	portalTopic, bridgeTopic := addrWord(portal), addrWord(bridge)
	var transferred big.Int
	balance := new(big.Int).Set(blockEndBalance)

	// Reverse later transfers to recover the Portal balance immediately after migration.
	for i := len(receipts) - 1; i >= 0; i-- {
		receipt := receipts[i]
		if receipt.Status != types.ReceiptStatusSuccessful {
			continue
		}
		isMigration := receipt.TxHash == tx
		for _, entry := range receipt.Logs {
			if entry.Address != token || len(entry.Topics) == 0 || entry.Topics[0] != transferTopic {
				continue
			}
			if len(entry.Topics) != 3 || len(entry.Data) != 32 {
				return fmt.Errorf("malformed CELO Transfer event in %s", receipt.TxHash)
			}
			from, to := entry.Topics[1], entry.Topics[2]
			value := new(big.Int).SetBytes(entry.Data)
			if isMigration {
				if from == portalTopic && to == bridgeTopic {
					transferred.Add(&transferred, value)
				}
				continue
			}
			if from == portalTopic {
				balance.Add(balance, value)
			}
			if to == portalTopic {
				balance.Sub(balance, value)
			}
		}
		if isMigration {
			break
		}
	}
	if transferred.Sign() == 0 || transferred.Cmp(amount) != 0 {
		return fmt.Errorf("legacy Portal transferred %s wei to the L1 bridge during migration, expected %s", &transferred, amount)
	}
	if balance.Sign() != 0 {
		return fmt.Errorf("legacy Portal balance %s wei immediately after migration, expected zero (block-end balance %s wei)", balance, blockEndBalance)
	}
	return nil
}

func (c *checker) checkNextGasLimit(ctx context.Context, current *block) error {
	next, err := getBlock(ctx, c.l2, hexutil.EncodeUint64(uint64(current.Number)+1), true)
	if err != nil {
		return err
	}
	if next.ParentHash != current.Hash {
		return errors.New("canonical activation block changed")
	}
	info, _, err := c.l1Info(next)
	if err != nil {
		return err
	}
	origin, err := getBlock(ctx, c.l1, hexutil.EncodeUint64(info.Number), false)
	if err != nil {
		return err
	}
	if origin.Hash != info.BlockHash {
		return errors.New("next block's L1 origin is not canonical")
	}
	gas, err := c.gasLimitAt(ctx, origin)
	if err != nil {
		return err
	}
	if uint64(next.GasLimit) != gas {
		return fmt.Errorf("next block gas limit %d did not return to %d", next.GasLimit, gas)
	}
	return nil
}

func checkFailureLog(path string, parent common.Hash) error {
	if path == "" {
		fmt.Println("Sequencer log verification skipped (--reth-log omitted)")
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "Building CGTv2 fallback payload") && strings.Contains(strings.ToLower(line), strings.ToLower(parent.Hex())) &&
			(strings.Contains(line, "reverted or halted") || strings.Contains(line, "CGTv2 completion flag")) {
			return nil
		}
	}
	return errors.New("no matching CGTv2 execution failure in the sequencer log")
}
