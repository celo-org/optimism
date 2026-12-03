package main

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestCheckPayloadRejectsMissingOrReorderedDeposits(t *testing.T) {
	l1Info := hexutil.Bytes{0x7e, 1}
	deposit := hexutil.Bytes{0x7e, 2}
	funding := hexutil.Bytes{0x7e, 3}
	hashes := []common.Hash{crypto.Keccak256Hash(l1Info), crypto.Keccak256Hash(deposit), crypto.Keccak256Hash(funding)}
	expected := []hexutil.Bytes{l1Info, deposit, funding}
	require.NoError(t, checkPayload(hashes, expected))
	require.Error(t, checkPayload(hashes[:2], expected))
	hashes[1], hashes[2] = hashes[2], hashes[1]
	require.Error(t, checkPayload(hashes, expected))
}

func TestCheckPortalDrain(t *testing.T) {
	portal := common.Address{1}
	bridge := common.Address{2}
	token := common.Address{3}
	user := common.Address{4}
	migrationHash := common.Hash{5}
	transferTopic := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	transfer := func(from, to common.Address, amount int64) *types.Log {
		return &types.Log{
			Address: token,
			Topics:  []common.Hash{transferTopic, addrWord(from), addrWord(to)},
			Data:    common.BigToHash(big.NewInt(amount)).Bytes(),
		}
	}
	migration := &types.Receipt{
		TxHash: migrationHash,
		Status: types.ReceiptStatusSuccessful,
		Logs:   []*types.Log{transfer(portal, bridge, 100)},
	}
	for _, tt := range []struct {
		name         string
		later        []*types.Log
		blockBalance int64
		wantErr      string
	}{
		{name: "full drain"},
		{name: "direct transfer after migration", later: []*types.Log{transfer(user, portal, 7)}, blockBalance: 7},
		{name: "leftover despite later credit", later: []*types.Log{transfer(user, portal, 7)}, blockBalance: 8, wantErr: "immediately after migration"},
		{name: "leftover hidden by later debit", later: []*types.Log{transfer(portal, user, 1)}, wantErr: "immediately after migration"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipts := types.Receipts{migration}
			if len(tt.later) != 0 {
				receipts = append(receipts, &types.Receipt{Status: types.ReceiptStatusSuccessful, Logs: tt.later})
			}
			err := checkPortalDrain(receipts, migrationHash, token, portal, bridge, big.NewInt(100), big.NewInt(tt.blockBalance))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
	require.ErrorContains(t,
		checkPortalDrain(types.Receipts{migration}, migrationHash, token, portal, bridge, big.NewInt(99), big.NewInt(0)),
		"transferred 100 wei",
	)
}

func TestSimulationAppliesFundingMintAndValue(t *testing.T) {
	chainConfig := *params.AllEthashProtocolChanges
	chainConfig.Optimism = &params.OptimismConfig{}
	chainConfig.BedrockBlock = big.NewInt(0)
	chainConfig.RegolithTime = new(uint64)
	database, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	blockContext := vm.BlockContext{
		CanTransfer: core.CanTransfer, Transfer: core.Transfer,
		BlockNumber: big.NewInt(1), Difficulty: big.NewInt(0), BaseFee: big.NewInt(1),
	}
	simulation := simulation{
		state: database, evm: vm.NewEVM(blockContext, database, &chainConfig, vm.Config{}),
		gas: core.NewGasPool(100_000),
	}
	sender := common.HexToAddress("0xaa")
	reserve := common.HexToAddress("0xbb")
	deposit := &optypes.DepositTx{From: sender, To: &reserve, Mint: big.NewInt(999), Value: big.NewInt(999), Gas: 100_000}
	encoded, err := deposit.MarshalBinary()
	require.NoError(t, err)
	_, err = simulation.applyDeposit(encoded, true)
	require.NoError(t, err)
	require.Equal(t, uint64(999), database.GetBalance(reserve).Uint64())
	require.True(t, database.GetBalance(sender).IsZero())
}

func TestFailureLogOptional(t *testing.T) {
	require.NoError(t, checkFailureLog("", common.HexToHash("0x11")))
}

func TestFailureLogRejectsAlreadyActive(t *testing.T) {
	parent := common.HexToHash("0x11")
	path := filepath.Join(t.TempDir(), "sequencer.log")
	prefix := "Building CGTv2 fallback payload parent=" + parent.Hex() + " error="
	require.NoError(t, os.WriteFile(path, []byte(prefix+"CGT is already active"), 0600))
	require.Error(t, checkFailureLog(path, parent))
	require.NoError(t, os.WriteFile(path, []byte(prefix+"required CGTv2 upgrade deposit 2 reverted or halted"), 0600))
	require.NoError(t, checkFailureLog(path, parent))
	require.Error(t, checkFailureLog(path, common.HexToHash("0x22")))
}

type gasLimitRPC struct {
	blocks map[string]*block
}

func (s *gasLimitRPC) GetBlockByNumber(number string, _ bool) *block {
	return s.blocks[number]
}

func (*gasLimitRPC) Call(_ map[string]any, _ rpc.BlockNumberOrHash) hexutil.Bytes {
	return common.BigToHash(big.NewInt(60_000_000)).Bytes()
}

func gasLimitClient(t *testing.T, service *gasLimitRPC) *rpc.Client {
	t.Helper()
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", service))
	t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)
	return client
}

func TestNextGasLimitUsesL2Base(t *testing.T) {
	origin := &block{Number: 40, Hash: common.Hash{1}}
	current := &block{Number: 50, Hash: common.Hash{2}, GasLimit: 77_100_000}
	next := &block{Number: 51, ParentHash: current.Hash, GasLimit: 30_000_000}
	cfg := rollup.Config{}
	l1Info, err := derive.L1InfoDeposit(&cfg, nil, eth.SystemConfig{}, 1,
		eth.HeaderBlockInfoTrusted(origin.Hash, &types.Header{Number: big.NewInt(40), BaseFee: big.NewInt(1)}), 0)
	require.NoError(t, err)
	raw, err := json.Marshal(l1Info)
	require.NoError(t, err)
	next.Transactions = []json.RawMessage{raw}

	c := &checker{
		config: cfg,
		l1:     gasLimitClient(t, &gasLimitRPC{blocks: map[string]*block{origin.numberTag(): origin}}),
		l2:     gasLimitClient(t, &gasLimitRPC{blocks: map[string]*block{next.numberTag(): next}}),
	}
	require.NoError(t, c.checkNextGasLimit(t.Context(), current, 30_000_000))
}
