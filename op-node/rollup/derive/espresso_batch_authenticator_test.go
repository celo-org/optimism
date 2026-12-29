package derive

import (
	"context"
	"errors"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/bindings/batchauthenticator"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
	"github.com/ethereum-optimism/optimism/op-service/testutils"
)

// batchInfoAuthenticatedTopic is the event's topic as the binding declares it.
var batchInfoAuthenticatedTopic = func() common.Hash {
	parsed, err := batchauthenticator.BatchAuthenticatorMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return parsed.Events["BatchInfoAuthenticated"].ID
}()

// batchAuthLog builds a BatchInfoAuthenticated log as emitted by the
// BatchAuthenticator contract at address authenticatorAddr: Topics[0] is the
// event signature hash, Topics[1] is the indexed caller (the address that
// emitted the event), and the commitment is the first 32 bytes of the data.
func batchAuthLog(authenticatorAddr, caller common.Address, commitment common.Hash) *types.Log {
	return &types.Log{
		Address: authenticatorAddr,
		Topics: []common.Hash{
			batchInfoAuthenticatedTopic,
			common.BytesToHash(caller.Bytes()),
		},
		Data: commitment.Bytes(),
	}
}

func TestComputeCalldataBatchHash(t *testing.T) {
	data := []byte("hello world")
	hash := ComputeCalldataBatchHash(data)
	expected := crypto.Keccak256Hash(data)
	require.Equal(t, expected, hash)
}

func TestComputeCalldataBatchHashEmpty(t *testing.T) {
	hash := ComputeCalldataBatchHash([]byte{})
	expected := crypto.Keccak256Hash([]byte{})
	require.Equal(t, expected, hash)
}

func TestComputeBlobBatchHash(t *testing.T) {
	h1 := common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000001")
	h2 := common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000002")

	hash := ComputeBlobBatchHash([]common.Hash{h1, h2})

	// Manually compute expected: keccak256(h1 ++ h2)
	concatenated := make([]byte, 64)
	copy(concatenated[0:32], h1[:])
	copy(concatenated[32:64], h2[:])
	expected := crypto.Keccak256Hash(concatenated)
	require.Equal(t, expected, hash)
}

// TestComputeBlobBatchHashVector pins the commitment for two versioned hashes. celo-kona's
// test_compute_blob_batch_hash_vector pins the same value, so both clients derive the same
// commitment for a blob batch.
func TestComputeBlobBatchHashVector(t *testing.T) {
	h1 := common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000001")
	h2 := common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000002")
	hash := ComputeBlobBatchHash([]common.Hash{h1, h2})
	require.Equal(t, common.HexToHash("0xf1d9d2256e130f31f05b03d122e1285cf54333833da249d21f23a9aabb824965"), hash)
}

func TestComputeBlobBatchHashSingle(t *testing.T) {
	h := common.HexToHash("0xabcdef")
	hash := ComputeBlobBatchHash([]common.Hash{h})
	expected := crypto.Keccak256Hash(h[:])
	require.Equal(t, expected, hash)
}

// buildL1Chain creates a chain of L1BlockRef values with proper parent-hash linkage.
// The chain goes from block number `start` to `end` (inclusive).
// Returns a slice indexed by block number (relative to start), and the full map by number.
func buildL1Chain(rng *rand.Rand, start, end uint64) map[uint64]eth.L1BlockRef {
	chain := make(map[uint64]eth.L1BlockRef)
	for num := start; num <= end; num++ {
		ref := eth.L1BlockRef{
			Number: num,
			Hash:   testutils.RandomHash(rng),
		}
		if num > start {
			ref.ParentHash = chain[num-1].Hash
		}
		chain[num] = ref
	}
	return chain
}

func TestCollectAuthenticatedBatches(t *testing.T) {
	logger := testlog.Logger(t, log.LevelDebug)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(1234))
	caches := NewBatchAuthCaches()

	authenticatorAddr := common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")
	caller := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	batchHash := crypto.Keccak256Hash([]byte("test batch data"))

	// Build a matching receipt
	matchingReceipts := types.Receipts{
		{
			Status: types.ReceiptStatusSuccessful,
			Logs:   []*types.Log{batchAuthLog(authenticatorAddr, caller, batchHash)},
		},
	}
	emptyReceipts := types.Receipts{}

	// expectChainTraversal sets up mock expectations for a backward parent-hash
	// traversal from chain[end] down to chain[start]. For each block it expects
	// FetchReceipts (by hash), and for all blocks except the first (end) it
	// expects L1BlockRefByHash to resolve the parent hash.
	// receiptsByBlock allows overriding receipts for specific block numbers.
	expectChainTraversal := func(l1F *testutils.MockL1Source, chain map[uint64]eth.L1BlockRef, start, end uint64, receiptsByBlock map[uint64]types.Receipts) {
		for num := end; num >= start; num-- {
			ref := chain[num]
			receipts := emptyReceipts
			if r, ok := receiptsByBlock[num]; ok {
				receipts = r
			}
			l1F.ExpectFetchReceipts(ref.Hash, nil, optypes.FromGethReceipts(receipts), nil)
			// L1BlockRefByHash is called for every block except the first one (ref itself)
			if num > start {
				l1F.ExpectL1BlockRefByHash(chain[num-1].Hash, chain[num-1], nil)
			}
			if num == 0 {
				break // avoid underflow
			}
		}
	}

	t.Run("found in same block", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// Auth event is in block 200 (same block as ref). Traversal goes 200 -> 100.
		expectChainTraversal(l1F, chain, 100, 200, map[uint64]types.Receipts{
			200: matchingReceipts,
		})

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Equal(t, caller, result[batchHash])
		require.Len(t, result, 1)
		l1F.AssertExpectations(t)
	})

	t.Run("found in earliest block of window", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// Auth event is in block 100 (last block of the lookback window).
		expectChainTraversal(l1F, chain, 100, 200, map[uint64]types.Receipts{
			100: matchingReceipts,
		})

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Equal(t, caller, result[batchHash])
		require.Len(t, result, 1)
		l1F.AssertExpectations(t)
	})

	t.Run("not found", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// No auth event in any block in the window
		expectChainTraversal(l1F, chain, 100, 200, nil)

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Len(t, result, 0)
		l1F.AssertExpectations(t)
	})

	t.Run("low block number - window clamps to 0", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 0, 10)
		ref := chain[10]

		// Window should clamp to [0, 10]. Auth event is in block 10.
		expectChainTraversal(l1F, chain, 0, 10, map[uint64]types.Receipts{
			10: matchingReceipts,
		})

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Equal(t, caller, result[batchHash])
		require.Len(t, result, 1)
		l1F.AssertExpectations(t)
	})

	t.Run("multiple hashes collected", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 0, 10)
		ref := chain[10]

		batchHash2 := crypto.Keccak256Hash([]byte("second batch"))
		caller2 := common.HexToAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		multiReceipts := types.Receipts{
			{
				Status: types.ReceiptStatusSuccessful,
				Logs: []*types.Log{
					batchAuthLog(authenticatorAddr, caller, batchHash),
					batchAuthLog(authenticatorAddr, caller2, batchHash2),
				},
			},
		}

		// Both auth events are in block 10
		expectChainTraversal(l1F, chain, 0, 10, map[uint64]types.Receipts{
			10: multiReceipts,
		})

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Len(t, result, 2)
		require.Equal(t, caller, result[batchHash])
		require.Equal(t, caller2, result[batchHash2])
		l1F.AssertExpectations(t)
	})

	t.Run("newest caller wins when commitment authenticated twice", func(t *testing.T) {
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		caller2 := common.HexToAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
		// Older block 100 authenticates batchHash with caller2; newer block 200
		// authenticates the same batchHash with caller. The newest (block 200)
		// caller must win.
		olderReceipts := types.Receipts{
			{
				Status: types.ReceiptStatusSuccessful,
				Logs:   []*types.Log{batchAuthLog(authenticatorAddr, caller2, batchHash)},
			},
		}
		expectChainTraversal(l1F, chain, 100, 200, map[uint64]types.Receipts{
			200: matchingReceipts, // caller
			100: olderReceipts,    // caller2
		})

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.NoError(t, err)
		require.Len(t, result, 1)
		require.Equal(t, caller, result[batchHash])
		l1F.AssertExpectations(t)
	})
}

// TestCollectAuthenticatedBatchesBlockRefCache verifies that the block ref LRU cache
// eliminates redundant L1BlockRefByHash RPC calls when processing consecutive L1 blocks.
// On the first call (block N), all ~100 L1BlockRefByHash calls are made. On the second
// call (block N+1), the overlapping window means ~99 block refs are already cached,
// so only 1 new L1BlockRefByHash call is needed.
func TestCollectAuthenticatedBatchesBlockRefCache(t *testing.T) {
	logger := testlog.Logger(t, log.LevelDebug)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(5678))
	caches := NewBatchAuthCaches()

	authenticatorAddr := common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")
	emptyReceipts := types.Receipts{}

	// Build a chain long enough for two consecutive lookback windows:
	// Block 200's window is [100, 200], block 201's window is [101, 201].
	chain := buildL1Chain(rng, 100, 201)

	// --- First call: block 200, window [100, 200] ---
	// Expects all 101 FetchReceipts calls and 100 L1BlockRefByHash calls (full traversal).
	l1F := &testutils.MockL1Source{}
	for num := uint64(200); num >= 100; num-- {
		ref := chain[num]
		l1F.ExpectFetchReceipts(ref.Hash, nil, optypes.FromGethReceipts(emptyReceipts), nil)
		if num > 100 {
			l1F.ExpectL1BlockRefByHash(chain[num-1].Hash, chain[num-1], nil)
		}
	}

	result, err := CollectAuthenticatedBatches(ctx, l1F, chain[200], authenticatorAddr, caches, logger)
	require.NoError(t, err)
	require.Len(t, result, 0)
	l1F.AssertExpectations(t)

	// --- Second call: block 201, window [101, 201] ---
	// Both receipt and block ref caches are warm for blocks [100, 200].
	// Only block 201 needs FetchReceipts (new block, not in receipt cache).
	// Only block 200 needs L1BlockRefByHash resolution — but it was cached as the
	// `ref` of the previous call (we cache ref.Hash -> ref at the top of the function).
	// So NO L1BlockRefByHash calls should be needed at all.
	l1F2 := &testutils.MockL1Source{}
	// Only block 201's receipts are uncached
	l1F2.ExpectFetchReceipts(chain[201].Hash, nil, optypes.FromGethReceipts(emptyReceipts), nil)
	// All block refs in [101, 200] are cached from the first call, and block 200
	// was cached as the ref argument. No L1BlockRefByHash calls expected.

	result2, err := CollectAuthenticatedBatches(ctx, l1F2, chain[201], authenticatorAddr, caches, logger)
	require.NoError(t, err)
	require.Len(t, result2, 0)
	l1F2.AssertExpectations(t)
}

// TestCollectAuthenticatedBatchesResetOnNotFound verifies that when an L1 block
// in the lookback window is no longer available (FetchReceipts or L1BlockRefByHash
// returns ethereum.NotFound, e.g. after a reorg orphaned it), CollectAuthenticatedBatches
// returns a ResetError rather than a TemporaryError. A TemporaryError would cause the
// pipeline to retry the same step forever (a silent stall); a ResetError makes it
// re-derive from a canonical origin, matching how the calldata/blob data sources
// classify a missing ref block.
func TestCollectAuthenticatedBatchesResetOnNotFound(t *testing.T) {
	logger := testlog.Logger(t, log.LevelDebug)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(9012))

	authenticatorAddr := common.HexToAddress("0x1234567890abcdef1234567890abcdef12345678")
	emptyReceipts := types.Receipts{}

	t.Run("FetchReceipts NotFound on an ancestor", func(t *testing.T) {
		caches := NewBatchAuthCaches()
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// Block 200 (ref) is fetched fine and its parent ref resolves, then the
		// ancestor block 199's receipts come back NotFound.
		l1F.ExpectFetchReceipts(chain[200].Hash, nil, optypes.FromGethReceipts(emptyReceipts), nil)
		l1F.ExpectL1BlockRefByHash(chain[199].Hash, chain[199], nil)
		l1F.ExpectFetchReceipts(chain[199].Hash, nil, optypes.Receipts(nil), ethereum.NotFound)

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.Nil(t, result)
		require.ErrorIs(t, err, ErrReset)
		require.ErrorIs(t, err, ethereum.NotFound)
		l1F.AssertExpectations(t)
	})

	t.Run("L1BlockRefByHash NotFound on an ancestor", func(t *testing.T) {
		caches := NewBatchAuthCaches()
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// Block 200 (ref) is fetched fine, but resolving its parent ref (block 199)
		// comes back NotFound.
		l1F.ExpectFetchReceipts(chain[200].Hash, nil, optypes.FromGethReceipts(emptyReceipts), nil)
		l1F.ExpectL1BlockRefByHash(chain[199].Hash, eth.L1BlockRef{}, ethereum.NotFound)

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.Nil(t, result)
		require.ErrorIs(t, err, ErrReset)
		require.ErrorIs(t, err, ethereum.NotFound)
		l1F.AssertExpectations(t)
	})

	t.Run("non-NotFound error stays temporary", func(t *testing.T) {
		caches := NewBatchAuthCaches()
		l1F := &testutils.MockL1Source{}
		chain := buildL1Chain(rng, 100, 200)
		ref := chain[200]

		// A transient RPC failure (not NotFound) must remain a TemporaryError so the
		// pipeline retries rather than resetting.
		l1F.ExpectFetchReceipts(chain[200].Hash, nil, optypes.Receipts(nil), errors.New("connection refused"))

		result, err := CollectAuthenticatedBatches(ctx, l1F, ref, authenticatorAddr, caches, logger)
		require.Nil(t, result)
		require.ErrorIs(t, err, ErrTemporary)
		require.NotErrorIs(t, err, ErrReset)
		l1F.AssertExpectations(t)
	})
}

// The derivation pipeline relies on the contract emitting exactly this event.
func TestBatchInfoAuthenticatedTopic(t *testing.T) {
	expected := crypto.Keccak256Hash([]byte("BatchInfoAuthenticated(bytes32,address)"))
	require.Equal(t, expected, batchInfoAuthenticatedTopic)
}
