package batcher

// Espresso loading tests cover reading batches from the streamer and adding
// their blocks to the channel manager for publication to L1. They check batch
// draining, cursor advancement, reset exclusion, stale snapshots, Peek timeouts,
// and publication signals. See espresso_block_loader_test.go for range selection
// and reset recovery, and espresso_driver_test.go for session lifecycle and setup.

import (
	"context"
	"errors"
	"io"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
	txmgrmocks "github.com/ethereum-optimism/optimism/op-service/txmgr/mocks"
)

// loadingTestStreamer leaves the current batch in place until it is advanced.
type loadingTestStreamer struct {
	espressoStreamer
	batches      []*derivation.EspressoBatch
	peekCalls    int
	advanceCalls int
	positions    []eth.L2BlockRef
}

func (s *loadingTestStreamer) Peek(context.Context) *derivation.EspressoBatch {
	s.peekCalls++
	if s.advanceCalls >= len(s.batches) {
		return nil
	}
	return s.batches[s.advanceCalls]
}

func (s *loadingTestStreamer) AdvancePosition() {
	s.advanceCalls++
}

func (s *loadingTestStreamer) SetBatchPosition(position eth.L2BlockRef) {
	s.positions = append(s.positions, position)
	// Like the SDK cache, retain a candidate that extends the new anchor.
	if s.advanceCalls < len(s.batches) {
		next := s.batches[s.advanceCalls]
		if next.Number() == position.Number+1 && next.BatchHeader.ParentHash == position.Hash {
			return
		}
	}
	s.batches = nil
}

// loadingBarrier pauses an operation at an observable boundary. Release is
// idempotent so cleanup can also release a goroutine after a failed assertion.
type loadingBarrier struct {
	entered     chan struct{}
	released    chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func newLoadingBarrier() *loadingBarrier {
	return &loadingBarrier{entered: make(chan struct{}), released: make(chan struct{})}
}

func (b *loadingBarrier) wait() {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.released
}

func (b *loadingBarrier) release() {
	b.releaseOnce.Do(func() { close(b.released) })
}

// gatedLoadingStreamer records concurrent calls independently of the production
// lock, including when a regression lets a reset run during an in-flight batch.
// Gates run outside mu so the fake does not supply the exclusion being tested.
type gatedLoadingStreamer struct {
	espressoStreamer
	mu           sync.Mutex
	batch        *derivation.EspressoBatch
	peekCalls    int
	advanceCalls int
	positions    []eth.L2BlockRef
	operations   []string
	onPeek       func()
	onAdvance    func()
	onPosition   func()
}

func (s *gatedLoadingStreamer) Peek(context.Context) *derivation.EspressoBatch {
	s.mu.Lock()
	s.peekCalls++
	batch := s.batch
	s.mu.Unlock()
	if s.onPeek != nil {
		s.onPeek()
	}
	return batch
}

func (s *gatedLoadingStreamer) AdvancePosition() {
	if s.onAdvance != nil {
		s.onAdvance()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advanceCalls++
	s.operations = append(s.operations, "advance")
	s.batch = nil
}

func (s *gatedLoadingStreamer) SetBatchPosition(position eth.L2BlockRef) {
	if s.onPosition != nil {
		s.onPosition()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.positions = append(s.positions, position)
	s.operations = append(s.operations, "re-anchor")
	if s.batch != nil && s.batch.Number() == position.Number+1 && s.batch.BatchHeader.ParentHash == position.Hash {
		return
	}
	s.batch = nil
}

func (s *gatedLoadingStreamer) setBatch(batch *derivation.EspressoBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batch = batch
}

// Probe without starting a mutex waiter, which would prevent synctest quiescence.
func requireEspressoStreamerLocked(t *testing.T, batcher *BatchSubmitter) {
	t.Helper()
	available := batcher.espressoStreamerMutex.TryLock()
	if available {
		batcher.espressoStreamerMutex.Unlock()
	}
	require.False(t, available, "the operation must hold the streamer lock at this boundary")
}

func newEspressoLoadingTest(t *testing.T) (*BatchSubmitter, *loadingTestStreamer, *eth.SyncStatus) {
	t.Helper()
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil)
	streamer := &loadingTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	return batcher, streamer, status
}

func newEspressoLoadingTestBatcher(t *testing.T) (*BatchSubmitter, *mockL2EndpointProvider, *eth.SyncStatus) {
	t.Helper()
	batcher, endpoints := setup(t, nil)
	batcher.Config.NetworkTimeout = time.Second
	batcher.Config.Espresso.PollInterval = time.Millisecond
	status := &eth.SyncStatus{
		HeadL1:    eth.L1BlockRef{Number: genesisL1Origin},
		CurrentL1: eth.L1BlockRef{Number: genesisL1Origin},
		LocalSafeL2: eth.L2BlockRef{
			Number:   10,
			Hash:     common.Hash{10},
			L1Origin: batcher.RollupConfig.Genesis.L1,
		},
		UnsafeL2: eth.L2BlockRef{Number: 12, Hash: common.Hash{12}},
	}
	return batcher, endpoints, status
}

func newEspressoLoadingBatch(t *testing.T, batcher *BatchSubmitter, number int64, parent common.Hash) (*derivation.EspressoBatch, *types.Block) {
	t.Helper()
	block := newMiniL2BlockWithChainIDAndNumberParent(0, batcher.RollupConfig.L2ChainID, big.NewInt(number), parent)
	batch, err := derivation.BlockToEspressoBatch(batcher.RollupConfig, block)
	require.NoError(t, err)
	return batch, block
}

func requireEspressoStreamerUnlocked(t *testing.T, batcher *BatchSubmitter) {
	t.Helper()
	require.True(t, batcher.espressoStreamerMutex.TryLock(), "the operation must release the streamer lock before returning")
	batcher.espressoStreamerMutex.Unlock()
}

func runEspressoLoadingUntilPublish(t *testing.T, batcher *BatchSubmitter) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(1)
	published := make(chan pubInfo, 1)
	go batcher.espressoBatchLoadingLoop(ctx, &wg, published, make(chan int64, 1))
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); receiveTestValue(t, done) })

	receiveTestValue(t, published)
	cancel()
	receiveTestValue(t, done)
}

// stalledPeekStreamer waits for the caller to cancel or time out each Peek.
type stalledPeekStreamer struct {
	espressoStreamer
	calls chan context.Context
}

func (s *stalledPeekStreamer) Peek(ctx context.Context) *derivation.EspressoBatch {
	s.calls <- ctx
	<-ctx.Done()
	return nil
}
func (*stalledPeekStreamer) SetBatchPosition(eth.L2BlockRef) {}

func TestEspressoLoadingLoopBoundsPeekAndRetries(t *testing.T) {
	batcher, endpoints := setup(t, nil)
	batcher.Config.NetworkTimeout = 20 * time.Millisecond
	batcher.Config.Espresso.PollInterval = time.Millisecond
	endpoints.rollupClient.Mock.On("SyncStatus").Return(&eth.SyncStatus{
		HeadL1:      eth.L1BlockRef{Number: genesisL1Origin},
		CurrentL1:   eth.L1BlockRef{Number: genesisL1Origin},
		LocalSafeL2: eth.L2BlockRef{Number: 1},
		SafeL2:      eth.L2BlockRef{Number: 1},
		UnsafeL2:    eth.L2BlockRef{Number: 1},
	}, nil)
	streamer := &stalledPeekStreamer{calls: make(chan context.Context, 4)}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(1)
	started := time.Now()
	go batcher.espressoBatchLoadingLoop(ctx, &wg, make(chan pubInfo, 1), make(chan int64, 1))
	t.Cleanup(func() { cancel(); wg.Wait() })
	var previous context.Context
	for range 2 {
		callCtx := receiveTestValue(t, streamer.calls)
		deadline, ok := callCtx.Deadline()
		require.True(t, ok)
		if previous == nil {
			require.False(t, deadline.Before(started.Add(batcher.Config.NetworkTimeout)), "Peek must receive the full configured budget")
		} else {
			previousDeadline, _ := previous.Deadline()
			require.True(t, deadline.After(previousDeadline), "each Peek needs a fresh deadline")
		}
		require.LessOrEqual(t, time.Until(deadline), batcher.Config.NetworkTimeout, "deadline must not exceed the configured timeout")
		if previous != nil {
			require.ErrorIs(t, previous.Err(), context.DeadlineExceeded)
		}
		require.NoError(t, ctx.Err())
		previous = callCtx
	}
	cancel()
}

func TestEspressoLoadingLoopDrainsConsecutiveBatches(t *testing.T) {
	batcher, streamer, status := newEspressoLoadingTest(t)
	batch11, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	batch12, block12 := newEspressoLoadingBatch(t, batcher, 12, block11.Hash())
	streamer.batches = []*derivation.EspressoBatch{batch11, batch12}

	runEspressoLoadingUntilPublish(t, batcher)

	require.Equal(t, 2, streamer.advanceCalls)
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
	require.Len(t, batcher.channelMgr.blocks, 2)
	require.Equal(t, block11.Hash(), batcher.channelMgr.blocks[0].Hash())
	require.Equal(t, block12.Hash(), batcher.channelMgr.blocks[1].Hash())
	require.Equal(t, block12.Hash(), batcher.channelMgr.tip)
	requireEspressoStreamerUnlocked(t, batcher)
}

// Empty state must follow canonical safe progress even when pruning hid the
// current candidate; buffered unsafe blocks must retain their loading position.
func TestEspressoLoadingRecoversCanonicalCursor(t *testing.T) {
	for _, scenario := range []string{"initially empty", "pruned empty", "same-height replacement", "buffered unsafe"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, _, status := newEspressoLoadingTestBatcher(t)
			_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			_, block12 := newEspressoLoadingBatch(t, batcher, 12, block11.Hash())
			batch13, block13 := newEspressoLoadingBatch(t, batcher, 13, block12.Hash())
			batch14, block14 := newEspressoLoadingBatch(t, batcher, 14, block13.Hash())
			status.LocalSafeL2 = eth.L2BlockRef{Number: 12, Hash: block12.Hash(), L1Origin: batch13.L1Origin()}
			status.UnsafeL2 = eth.L2BlockRef{Number: 14, Hash: block14.Hash()}
			streamer := &gatedLoadingStreamer{}
			streamer.onPosition = func() { streamer.setBatch(batch13) }
			batcher.espressoSession = &espressoSession{streamer: streamer}
			wantTip, wantLast := common.Hash{}, block13
			buffered := 0
			switch scenario {
			case "pruned empty":
				require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block12)))
				wantTip = block12.Hash()
			case "same-height replacement":
				_, replaced := newEspressoLoadingBatch(t, batcher, 12, common.Hash{0xff})
				require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(replaced)))
				batcher.channelMgr.PruneSafeBlocks(1)
			case "buffered unsafe":
				require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block13)))
				require.NoError(t, batcher.channelMgr.ensureChannelWithSpace(status.HeadL1.ID()))
				require.NoError(t, batcher.channelMgr.processBlocks())
				require.Zero(t, batcher.channelMgr.pendingBlocks())
				streamer.batch = batch14
				wantTip, wantLast, buffered = block13.Hash(), block14, 1
			}

			require.False(t, batcher.espressoSyncChannelManager(status, 0))
			require.Equal(t, wantTip, batcher.channelMgr.tip)
			require.Len(t, batcher.channelMgr.blocks, buffered)
			if buffered == 0 {
				require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
			} else {
				require.Empty(t, streamer.positions)
				require.Equal(t, block13.Hash(), batcher.channelMgr.blocks[0].Hash())
			}
			require.Equal(t, espressoLoadAdded, batcher.espressoLoadBatch(t.Context(), status, 0))
			require.Len(t, batcher.channelMgr.blocks, buffered+1)
			require.Equal(t, block13.Hash(), batcher.channelMgr.blocks[0].Hash())
			require.Equal(t, wantLast.Hash(), batcher.channelMgr.tip)
			require.Zero(t, batcher.espressoClearEpoch)
			requireEspressoStreamerUnlocked(t, batcher)
		})
	}
}

func TestEspressoLoadingLoopPublishesWhileOutOfSync(t *testing.T) {
	for _, scenario := range []string{"zero local-safe head", "reversed CurrentL1"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, streamer, status := newEspressoLoadingTest(t)
			_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block11)))
			batch12, _ := newEspressoLoadingBatch(t, batcher, 12, block11.Hash())
			streamer.batches = []*derivation.EspressoBatch{batch12}
			previousL1 := status.CurrentL1
			if scenario == "zero local-safe head" {
				status.LocalSafeL2 = eth.L2BlockRef{}
			} else {
				previousL1.Number++
			}
			batcher.prevCurrentL1 = previousL1

			runEspressoLoadingUntilPublish(t, batcher)

			require.Zero(t, streamer.peekCalls, "out-of-sync ticks must publish existing work without loading")
			require.Zero(t, streamer.advanceCalls)
			require.Empty(t, streamer.positions)
			require.Len(t, batcher.channelMgr.blocks, 1)
			require.Equal(t, block11.Hash(), batcher.channelMgr.blocks[0].Hash())
			require.Equal(t, block11.Hash(), batcher.channelMgr.tip)
			require.Equal(t, previousL1, batcher.prevCurrentL1)
			require.Zero(t, batcher.espressoClearEpoch)
		})
	}
}

// Empty, already-safe, or canceled reads stop without advancing or buffering;
// only an already-safe batch re-anchors to the safe head.
func TestEspressoLoadBatchStopsWithoutAdvancing(t *testing.T) {
	for _, scenario := range []string{"empty", "stale", "canceled after Peek"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, _, status := newEspressoLoadingTestBatcher(t)
			batch, _ := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			streamer := &gatedLoadingStreamer{batch: batch}
			batcher.espressoSession = &espressoSession{streamer: streamer}
			switch scenario {
			case "empty":
				streamer.batch = nil
			case "stale":
				batch.BatchHeader.Number = big.NewInt(9)
			case "canceled after Peek":
				streamer.onPeek = cancel
			}

			require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(ctx, status, 0))
			if scenario == "canceled after Peek" {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			}
			requireEspressoStreamerUnlocked(t, batcher)
			require.Zero(t, streamer.advanceCalls)
			require.Empty(t, batcher.channelMgr.blocks)
			require.Equal(t, common.Hash{}, batcher.channelMgr.tip)
			if scenario == "stale" {
				require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions,
					"a stale batch must re-anchor to the canonical safe reference")
			} else {
				require.Empty(t, streamer.positions)
			}
			require.Equal(t, 1, streamer.peekCalls)
		})
	}
}

func TestEspressoLoadingLoopClearsRejectedBatches(t *testing.T) {
	for _, scenario := range []string{"malformed batch", "channel manager reorg"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, streamer, status := newEspressoLoadingTest(t)
			_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block11)))
			parent := block11.Hash()
			if scenario == "channel manager reorg" {
				parent = common.Hash{0xff}
			}
			batch12, _ := newEspressoLoadingBatch(t, batcher, 12, parent)
			if scenario == "malformed batch" {
				batch12.L1InfoDeposit = nil
			}
			streamer.batches = []*derivation.EspressoBatch{batch12}

			runEspressoLoadingUntilPublish(t, batcher)

			requireEspressoStreamerUnlocked(t, batcher)
			require.Zero(t, streamer.advanceCalls, "a rejected block must not advance the cursor")
			require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions,
				"the loading loop must execute the requested clear")
			require.EqualValues(t, 1, batcher.espressoClearEpoch)
			require.Empty(t, batcher.channelMgr.blocks)
			require.Equal(t, common.Hash{}, batcher.channelMgr.tip)
		})
	}
}

func TestEspressoLoadBatchResetReleasesStreamer(t *testing.T) {
	for _, scenario := range []string{"malformed batch", "channel manager reorg"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, streamer, status := newEspressoLoadingTest(t)
			_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block11)))
			parent := block11.Hash()
			if scenario == "channel manager reorg" {
				parent = common.Hash{0xff}
			}
			batch12, _ := newEspressoLoadingBatch(t, batcher, 12, parent)
			if scenario == "malformed batch" {
				batch12.L1InfoDeposit = nil
			}
			streamer.batches = []*derivation.EspressoBatch{batch12}

			require.Equal(t, espressoLoadReset, batcher.espressoLoadBatch(t.Context(), status, 0))
			requireEspressoStreamerUnlocked(t, batcher)
			require.Zero(t, streamer.advanceCalls, "a rejected block must not advance the cursor")
			require.Empty(t, streamer.positions)
			require.Len(t, batcher.channelMgr.blocks, 1, "the caller must perform the clear after the helper unlocks")
			require.Equal(t, block11.Hash(), batcher.channelMgr.tip)
		})
	}
}

// An obsolete reset request must preserve work queued after a completed reset.
// A request from the current epoch must still be allowed to clear that work.
func TestEspressoClearStatePreservesFreshWorkAfterReset(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	streamer := &loadingTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil)
	const epoch = uint64(7)
	batcher.espressoClearEpoch = epoch

	// The request belongs to the old epoch. Another reset completes and
	// fresh work arrives before that request is handled.
	batcher.clearState(t.Context())
	_, freshBlock := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	require.NoError(t, batcher.channelMgr.AddL2Block(freshBlock))

	batcher.espressoClearStateIfEpochMatches(t.Context(), epoch)

	require.EqualValues(t, epoch+1, batcher.espressoClearEpoch)
	require.Len(t, batcher.channelMgr.blocks, 1, "an obsolete reset request must preserve fresh work")
	require.Equal(t, freshBlock.Hash(), batcher.channelMgr.blocks[0].Hash())
	require.Equal(t, freshBlock.Hash(), batcher.channelMgr.tip)
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
	endpoints.rollupClient.AssertNumberOfCalls(t, "SyncStatus", 1)
	requireEspressoStreamerUnlocked(t, batcher)

	// A later rejection can refer to the fresh state, so it must not be
	// coalesced with the completed reset from the previous epoch.
	batcher.espressoClearStateIfEpochMatches(t.Context(), epoch+1)
	require.EqualValues(t, epoch+2, batcher.espressoClearEpoch)
	require.Empty(t, batcher.channelMgr.blocks)
	require.Zero(t, batcher.channelMgr.tip)
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2, status.LocalSafeL2}, streamer.positions)
	endpoints.rollupClient.AssertNumberOfCalls(t, "SyncStatus", 2)
	requireEspressoStreamerUnlocked(t, batcher)
}

// Overlapping reset requests from the same epoch must perform only one clear,
// even when the first reset releases the streamer lock during its RPC.
func TestEspressoClearStateSkipsAfterConcurrentReset(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	const epoch = uint64(7)
	batcher.espressoClearEpoch = epoch
	streamer := &loadingTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	rpc := newLoadingBarrier()
	endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil).Run(func(mock.Arguments) { rpc.wait() })
	ctx, cancel := context.WithCancel(t.Context())
	reset := make(chan struct{})
	t.Cleanup(func() { cancel(); rpc.release(); receiveTestValue(t, reset) })
	go func() {
		defer close(reset)
		batcher.clearState(ctx)
	}()
	receiveTestValue(t, rpc.entered)
	requireEspressoStreamerUnlocked(t, batcher)
	resetAvailable := batcher.espressoResetMutex.TryLock()
	if resetAvailable {
		batcher.espressoResetMutex.Unlock()
	}
	require.False(t, resetAvailable, "the reset must retain ownership while its RPC is pending")

	requested := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); rpc.release(); receiveTestValue(t, done) })
	go func() {
		defer close(done)
		close(requested)
		batcher.espressoClearStateIfEpochMatches(ctx, epoch)
	}()
	receiveTestValue(t, requested)
	rpc.release()
	receiveTestValue(t, reset)
	receiveTestValue(t, done)

	require.EqualValues(t, epoch+1, batcher.espressoClearEpoch)
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
	endpoints.rollupClient.AssertNumberOfCalls(t, "SyncStatus", 1)
	requireEspressoStreamerUnlocked(t, batcher)
}

// A loader reset must wait until an in-flight batch has been added and its cursor
// advanced. The reset then invalidates the old snapshot, while a fresh snapshot
// can load the canonical replacement below the old safe floor.
func TestEspressoLoaderResetWaitsForInFlightBatch(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	batch11, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	peek := newLoadingBarrier()
	advance := newLoadingBarrier()
	position := newLoadingBarrier()
	streamer := &gatedLoadingStreamer{batch: batch11, onPeek: peek.wait, onAdvance: advance.wait, onPosition: position.wait}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	resetStatus := *status
	resetStatus.LocalSafeL2 = eth.L2BlockRef{
		Number: 8, Hash: common.Hash{8}, L1Origin: status.LocalSafeL2.L1Origin,
	}
	endpoints.rollupClient.Mock.On("SyncStatus").Return(&resetStatus, nil).Once()
	loader := &BlockLoader{
		batcher:        batcher,
		queuedBlocks:   []eth.L2BlockRef{status.LocalSafeL2},
		prevSyncStatus: status,
	}

	loaded := make(chan struct{})
	var result espressoLoadResult
	t.Cleanup(func() { peek.release(); advance.release(); position.release(); receiveTestValue(t, loaded) })
	go func() {
		defer close(loaded)
		result = batcher.espressoLoadBatch(t.Context(), status, 0)
	}()
	receiveTestValue(t, peek.entered)
	requireEspressoStreamerLocked(t, batcher)
	peek.release()
	receiveTestValue(t, advance.entered)
	// Only the loader is running here, so it must own the streamer lock until
	// the block already added to the manager has its matching cursor advance.
	requireEspressoStreamerLocked(t, batcher)
	require.Equal(t, block11.Hash(), batcher.channelMgr.tip)

	reset := make(chan struct{})
	resetStarted := make(chan struct{})
	t.Cleanup(func() { peek.release(); advance.release(); position.release(); receiveTestValue(t, reset) })
	go func() {
		defer close(reset)
		close(resetStarted)
		loader.reset(t.Context())
	}()
	receiveTestValue(t, resetStarted)
	advance.release()
	receiveTestValue(t, loaded)
	// The final clear and re-anchor must still exclude batch loading.
	receiveTestValue(t, position.entered)
	requireEspressoStreamerLocked(t, batcher)
	position.release()
	receiveTestValue(t, reset)

	require.Equal(t, espressoLoadAdded, result)
	require.Equal(t, []string{"advance", "re-anchor"}, streamer.operations,
		"the complete batch must precede the reset's cursor change")
	require.Equal(t, 1, streamer.advanceCalls)
	require.Equal(t, []eth.L2BlockRef{resetStatus.LocalSafeL2}, streamer.positions)
	require.Empty(t, batcher.channelMgr.blocks)
	require.Equal(t, common.Hash{}, batcher.channelMgr.tip)
	require.EqualValues(t, 1, batcher.espressoClearEpoch)
	require.Nil(t, loader.queuedBlocks)
	require.Nil(t, loader.prevSyncStatus)
	requireEspressoStreamerUnlocked(t, batcher)

	// Continuing the old drain must not skip a canonical replacement below its
	// stale safe floor or overwrite the reset's cursor with the old safe head.
	replacement, block9 := newEspressoLoadingBatch(t, batcher, 9, resetStatus.LocalSafeL2.Hash)
	streamer.setBatch(replacement)
	require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(t.Context(), status, 0))
	require.Equal(t, 1, streamer.peekCalls)
	require.Equal(t, 1, streamer.advanceCalls)
	require.Equal(t, []eth.L2BlockRef{resetStatus.LocalSafeL2}, streamer.positions)
	require.Empty(t, batcher.channelMgr.blocks)

	// A fresh snapshot can load that same replacement normally.
	require.Equal(t, espressoLoadAdded, batcher.espressoLoadBatch(t.Context(), &resetStatus, 1))
	require.Equal(t, 2, streamer.peekCalls)
	require.Equal(t, 2, streamer.advanceCalls)
	require.Equal(t, []eth.L2BlockRef{resetStatus.LocalSafeL2}, streamer.positions)
	require.Len(t, batcher.channelMgr.blocks, 1)
	require.Equal(t, block9.Hash(), batcher.channelMgr.blocks[0].Hash())
	require.Equal(t, block9.Hash(), batcher.channelMgr.tip)
	requireEspressoStreamerUnlocked(t, batcher)
}

// Loading and reconciliation must pause while the reset RPC runs without the
// streamer lock, then reject pre-reset snapshots after success or cancellation.
func TestEspressoPendingResetInvalidatesLoadingAndReconciliation(t *testing.T) {
	for _, scenario := range []string{"success", "cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
			batch11, _ := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			streamer := &gatedLoadingStreamer{batch: batch11}
			batcher.espressoSession = &espressoSession{streamer: streamer}
			resetCtx, cancelReset := context.WithCancel(t.Context())
			rpc := newLoadingBarrier()
			var rpcStatus *eth.SyncStatus = status
			var rpcErr error
			if scenario == "cancellation" {
				rpcStatus, rpcErr = nil, context.Canceled
			}
			endpoints.rollupClient.Mock.On("SyncStatus").Return(rpcStatus, rpcErr).Once().
				Run(func(mock.Arguments) { rpc.wait() })

			reset := make(chan struct{})
			t.Cleanup(func() { cancelReset(); rpc.release(); receiveTestValue(t, reset) })
			go func() { defer close(reset); batcher.clearState(resetCtx) }()
			receiveTestValue(t, rpc.entered)
			requireEspressoStreamerUnlocked(t, batcher)

			checked := make(chan struct{})
			var result espressoLoadResult
			var skipDrain bool
			t.Cleanup(func() { cancelReset(); rpc.release(); receiveTestValue(t, checked) })
			go func() {
				defer close(checked)
				result = batcher.espressoLoadBatch(t.Context(), status, 0)
				skipDrain = batcher.espressoSyncChannelManager(status, 0)
			}()
			// Both operations must return while the reset RPC is still blocked:
			// pending-reset exclusion must not depend on holding the mutex.
			receiveTestValue(t, checked)
			require.Equal(t, espressoLoadStop, result)
			require.True(t, skipDrain)
			require.Zero(t, streamer.peekCalls)
			require.Zero(t, streamer.advanceCalls)
			require.Zero(t, batcher.prevCurrentL1)
			require.Zero(t, batcher.espressoClearEpoch, "the pending reset has not changed state yet")

			if scenario == "cancellation" {
				cancelReset()
			}
			rpc.release()
			receiveTestValue(t, reset)

			// Completion must still invalidate the pre-reset snapshot after the
			// pending marker has been removed, including on cancellation.
			require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(t.Context(), status, 0))
			require.True(t, batcher.espressoSyncChannelManager(status, 0))
			require.Zero(t, streamer.peekCalls, "loading cannot inspect a candidate using the pre-reset snapshot")
			require.Zero(t, streamer.advanceCalls)
			if scenario == "cancellation" {
				require.Empty(t, streamer.positions, "a cancelled reset must not invent a canonical cursor")
				require.Equal(t, eth.BlockID{}, batcher.channelMgr.l1OriginLastSubmittedChannel)
			} else {
				require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
				require.Equal(t, status.LocalSafeL2.L1Origin, batcher.channelMgr.l1OriginLastSubmittedChannel)
			}
			require.Zero(t, batcher.prevCurrentL1, "stale reconciliation must not update its L1 baseline")
			require.Empty(t, batcher.channelMgr.blocks)
			require.Equal(t, common.Hash{}, batcher.channelMgr.tip)
			require.EqualValues(t, 1, batcher.espressoClearEpoch)
			requireEspressoStreamerUnlocked(t, batcher)
		})
	}
}

// Pending Espresso resets must preserve ready frames until canonical work can
// be published; non-Espresso publication must ignore the pending marker.
func TestEspressoPendingResetExcludesPublication(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled bool
	}{
		{name: "Espresso enabled", enabled: true},
		{name: "Espresso disabled", enabled: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
			batcher.Config.Espresso.Enabled = mode.enabled
			batcher.L1Client = &fakeL1Client{}
			// Route accidental send-path entry to the buffered auth-error receipt.
			batcher.batchAuth = nil
			if mode.enabled {
				batcher.espressoSession = &espressoSession{streamer: &loadingTestStreamer{}}
			}
			cfg := defaultTestChannelConfig()
			cfg.CompressorConfig.TargetOutputSize = 1 // Produce a frame on the first block.
			batcher.channelMgr = NewChannelManager(batcher.Log, batcher.Metr, cfg, batcher.RollupConfig)
			_, oldBlock := newEspressoLoadingBatch(t, batcher, 11, common.Hash{0xff})
			require.NoError(t, batcher.channelMgr.AddL2Block(oldBlock))
			oldChannel, err := batcher.channelMgr.getReadyChannel(status.HeadL1.ID(), pubInfo{})
			require.NoError(t, err)
			require.True(t, oldChannel.HasTxData(), "publication must have ready work before the reset")
			pendingFrames := oldChannel.PendingFrames()

			// TxData can query gas prices. Its admission lock must be released
			// before that RPC, even when Espresso is enabled.
			gasPricer := txmgrmocks.NewTxManager(t)
			gasPricer.On("SuggestGasPriceCaps", mock.Anything).
				Return(nil, nil, nil, nil, errors.New("gas quote unavailable")).
				Run(func(mock.Arguments) { requireEspressoStreamerUnlocked(t, batcher) })
			batcher.channelMgr.cfgProvider = NewDynamicEthChannelConfig(
				batcher.Log, batcher.Config.NetworkTimeout, gasPricer, cfg, cfg)

			rpc := newLoadingBarrier()
			endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil).Once().
				Run(func(mock.Arguments) { rpc.wait() })
			resetCtx, cancelReset := context.WithCancel(t.Context())
			reset := make(chan struct{})
			t.Cleanup(func() { cancelReset(); rpc.release(); receiveTestValue(t, reset) })
			go func() { defer close(reset); batcher.clearState(resetCtx) }()
			receiveTestValue(t, rpc.entered)
			requireEspressoStreamerUnlocked(t, batcher)
			require.True(t, batcher.espressoResetPending)

			receipts := make(chan txmgr.TxReceipt[txRef], 1)
			checked := make(chan struct{})
			var extracted txData
			var publicationErr error
			t.Cleanup(func() { cancelReset(); rpc.release(); receiveTestValue(t, checked) })
			go func() {
				defer close(checked)
				if mode.enabled {
					publicationErr = batcher.publishTxToL1(t.Context(), nil, receipts, nil, pubInfo{})
				} else {
					extracted, publicationErr = batcher.txDataForPublication(status.HeadL1.ID(), false, pubInfo{})
				}
			}()
			receiveTestValue(t, checked)
			if mode.enabled {
				require.ErrorIs(t, publicationErr, io.EOF)
				require.Equal(t, pendingFrames, oldChannel.PendingFrames(), "a pending reset must preserve old frames")
				require.Empty(t, receipts, "excluded publication must not reach the Espresso send path")
				gasPricer.AssertNotCalled(t, "SuggestGasPriceCaps", mock.Anything)
			} else {
				require.NoError(t, publicationErr, "the shared pending flag must not block non-Espresso publication")
				require.Positive(t, extracted.Len())
				require.Less(t, oldChannel.PendingFrames(), pendingFrames)
			}

			rpc.release()
			receiveTestValue(t, reset)
			require.False(t, batcher.espressoResetPending)
			_, freshBlock := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			require.NoError(t, batcher.channelMgr.AddL2Block(freshBlock))
			extracted, err = batcher.txDataForPublication(status.HeadL1.ID(), false, pubInfo{})
			require.NoError(t, err, "publication must resume with canonical work after reset")
			require.Positive(t, extracted.Len())
			gasPricer.AssertCalled(t, "SuggestGasPriceCaps", mock.Anything)
			requireEspressoStreamerUnlocked(t, batcher)
		})
	}
}

// Non-Espresso publication must consume ready channel data without acquiring the
// streamer mutex, even if that mutex is held and its reset marker is set.
func TestNonEspressoPublicationIgnoresStreamerLock(t *testing.T) {
	batcher, _, status := newEspressoLoadingTestBatcher(t)
	batcher.Config.Espresso.Enabled = false
	cfg := defaultTestChannelConfig()
	cfg.CompressorConfig.TargetOutputSize = 1
	batcher.channelMgr = NewChannelManager(batcher.Log, batcher.Metr, cfg, batcher.RollupConfig)
	_, block := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	require.NoError(t, batcher.channelMgr.AddL2Block(block))
	channel, err := batcher.channelMgr.getReadyChannel(status.HeadL1.ID(), pubInfo{})
	require.NoError(t, err)
	require.True(t, channel.HasTxData())

	batcher.espressoStreamerMutex.Lock()
	batcher.espressoResetPending = true
	done := make(chan struct{})
	var extracted txData
	var publicationErr error
	t.Cleanup(func() {
		batcher.espressoStreamerMutex.Unlock()
		receiveTestValue(t, done)
	})
	go func() {
		defer close(done)
		extracted, publicationErr = batcher.txDataForPublication(status.HeadL1.ID(), false, pubInfo{})
	}()
	receiveTestValue(t, done)
	require.NoError(t, publicationErr)
	require.Positive(t, extracted.Len())
}

// Reconciliation must hold the streamer lock while re-anchoring, so loading
// cannot observe a cursor that disagrees with the cleared channel manager.
func TestEspressoReconciliationHoldsStreamerLock(t *testing.T) {
	batcher, _, status := newEspressoLoadingTestBatcher(t)
	_, block12 := newEspressoLoadingBatch(t, batcher, 12, common.Hash{11})
	require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(block12)))
	position := newLoadingBarrier()
	streamer := &gatedLoadingStreamer{onPosition: position.wait}
	batcher.espressoSession = &espressoSession{streamer: streamer}

	reconciled := make(chan struct{})
	var skipDrain bool
	t.Cleanup(func() { position.release(); receiveTestValue(t, reconciled) })
	go func() {
		defer close(reconciled)
		skipDrain = batcher.espressoSyncChannelManager(status, 0)
	}()
	receiveTestValue(t, position.entered)
	requireEspressoStreamerLocked(t, batcher)

	position.release()
	receiveTestValue(t, reconciled)

	require.False(t, skipDrain)
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
	require.Empty(t, batcher.channelMgr.blocks)
	require.Zero(t, batcher.espressoClearEpoch,
		"reconciliation's own clear does not invalidate its current snapshot")
	requireEspressoStreamerUnlocked(t, batcher)
}

// A reset that lands during SyncStatus must invalidate that loading-loop tick
// before it can consume a replacement or re-anchor to the obsolete safe head.
func TestEspressoLoadingLoopInvalidatesSnapshotFetchedDuringReset(t *testing.T) {
	for _, phase := range []string{"completed", "pending"} {
		t.Run(phase, func(t *testing.T) {
			batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
			oldStatus := *status
			oldStatus.LocalSafeL2 = eth.L2BlockRef{
				Number: 12, Hash: common.Hash{0xff}, L1Origin: status.LocalSafeL2.L1Origin,
			}
			replacement, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
			require.NoError(t, batcher.channelMgr.AddL2Block(block11))
			streamer := &gatedLoadingStreamer{}
			batcher.espressoSession = &espressoSession{streamer: streamer}
			ctx, cancel := context.WithCancel(t.Context())
			firstStatus := newLoadingBarrier()
			resetRPC := newLoadingBarrier()
			endpoints.rollupClient.Mock.On("SyncStatus").Return(&oldStatus, nil).Once().
				Run(func(mock.Arguments) { firstStatus.wait() })
			endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil).Once().
				Run(func(mock.Arguments) { resetRPC.wait() })
			// Hold later ticks until cancellation so they cannot obscure what happened
			// to the snapshot that was already in flight when the reset landed.
			endpoints.rollupClient.Mock.On("SyncStatus").Return((*eth.SyncStatus)(nil), context.Canceled).
				Run(func(mock.Arguments) { <-ctx.Done() })

			var wg sync.WaitGroup
			wg.Add(1)
			published := make(chan pubInfo, 1)
			done := make(chan struct{})
			t.Cleanup(func() { firstStatus.release(); resetRPC.release(); cancel(); receiveTestValue(t, done) })
			go batcher.espressoBatchLoadingLoop(ctx, &wg, published, make(chan int64, 1))
			go func() { wg.Wait(); close(done) }()
			receiveTestValue(t, firstStatus.entered)

			resetCtx, cancelReset := context.WithCancel(t.Context())
			reset := make(chan struct{})
			t.Cleanup(func() { cancelReset(); firstStatus.release(); resetRPC.release(); cancel(); receiveTestValue(t, reset) })
			go func() { defer close(reset); batcher.clearState(resetCtx) }()
			receiveTestValue(t, resetRPC.entered)

			if phase == "pending" {
				// Finish the in-flight tick with its scripted status, then stop the
				// loop while the independent reset is still waiting for its RPC.
				cancel()
				firstStatus.release()
				receiveTestValue(t, done)
				require.Empty(t, published, "a pending reset must not signal publication of old buffered work")
				resetRPC.release()
				receiveTestValue(t, reset)
			} else {
				resetRPC.release()
				receiveTestValue(t, reset)
				streamer.setBatch(replacement)
				firstStatus.release()
				receiveTestValue(t, published)
				cancel()
				receiveTestValue(t, done)
			}

			require.Zero(t, streamer.peekCalls, "a reset during SyncStatus must invalidate that tick before draining")
			require.Zero(t, streamer.advanceCalls)
			require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions,
				"the stale safe head must not replace the reset's canonical cursor")
			require.Empty(t, batcher.channelMgr.blocks)
			require.EqualValues(t, 1, batcher.espressoClearEpoch)
			requireEspressoStreamerUnlocked(t, batcher)
		})
	}
}
