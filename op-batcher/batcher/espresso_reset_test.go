package batcher

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Queueing must pause for a pending consumer reset without clearing consumer
// state or losing its already submitted history.
func TestEspressoEnqueuePausesForPendingReset(t *testing.T) {
	batcher, streamer, status := newEspressoLoadingTest(t)
	queued := []eth.L2BlockRef{status.LocalSafeL2}
	loader := &BlockLoader{batcher: batcher, queuedBlocks: queued, prevSyncStatus: status}
	batcher.espressoRequestResetIfEpochMatches(t.Context(), 0)

	loader.EnqueueBlocks(t.Context(), inclusiveBlockRange{11, 12}, 0)

	require.Equal(t, queued, loader.queuedBlocks)
	require.Same(t, status, loader.prevSyncStatus)
	require.Empty(t, streamer.positions, "queueing must leave the consumer reset to loading")
	require.Zero(t, batcher.espressoClearEpoch)
	require.True(t, batcher.espressoResetPending)

	require.True(t, batcher.espressoResetIfPending(t.Context()))
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
	require.EqualValues(t, 1, batcher.espressoClearEpoch)
	require.False(t, batcher.espressoResetPending)
}

// A reset completed during a queue fetch invalidates that result, including an
// apparent reorg that must not discard the queue's history from a stale range.
func TestEspressoEnqueueDiscardsFetchAfterReset(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	streamer := &loadingTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	endpoints.rollupClient.ExpectSyncStatus(status, nil)
	queued := []eth.L2BlockRef{status.LocalSafeL2}
	loader := &BlockLoader{batcher: batcher, queuedBlocks: queued, prevSyncStatus: status}
	_, staleBlock := newEspressoLoadingBatch(t, batcher, 11, common.Hash{0xff})
	fetch := newLoadingBarrier()
	endpoints.ethClient.Mock.On("PayloadByNumber", staleBlock.NumberU64()).
		Return(blockAsPayloadEnv(t, staleBlock), new(error)).Once().Run(func(mock.Arguments) { fetch.wait() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		loader.EnqueueBlocks(t.Context(), inclusiveBlockRange{11, 12}, 0)
	}()
	t.Cleanup(func() { fetch.release(); receiveTestValue(t, done) })
	receiveTestValue(t, fetch.entered)
	batcher.espressoRequestResetIfEpochMatches(t.Context(), 0)
	require.True(t, batcher.espressoResetIfPending(t.Context()))
	fetch.release()
	receiveTestValue(t, done)

	require.Equal(t, queued, loader.queuedBlocks)
	require.Same(t, status, loader.prevSyncStatus)
	require.EqualValues(t, 1, batcher.espressoClearEpoch)
	require.False(t, batcher.espressoResetPending)
}

// Loading owns queue-requested consumer resets and finishes pending cleanup on
// shutdown, whether the request is waiting, in an RPC, or already completed.
func TestEspressoLoadingOwnsReset(t *testing.T) {
	for _, phase := range []string{"before tick", "during RPC", "completed"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				batcher, streamer, requests, replies := newResetRPCTest(t)
				batcher.Config.Espresso.PollInterval = time.Millisecond
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				const epoch = uint64(7)
				batcher.espressoRequestResetIfEpochMatches(ctx, epoch)
				require.True(t, batcher.espressoResetPending)
				require.Len(t, batcher.channelMgr.blocks, 1, "requesting must leave clearing to the owner")
				var wg sync.WaitGroup
				wg.Add(1)
				go batcher.espressoBatchLoadingLoop(ctx, &wg, make(chan pubInfo, 1), make(chan int64, 1))
				defer func() { cancel(); wg.Wait() }()

				anchor := eth.L2BlockRef{Number: 100, Hash: common.Hash{100}, L1Origin: eth.BlockID{Number: 60}}
				var rpcCtx context.Context
				if phase != "before tick" {
					rpcCtx = receiveTestValue(t, requests)
					if phase == "completed" {
						replies <- resetTestSyncResult{status: &eth.SyncStatus{HeadL1: eth.L1BlockRef{Number: 60}, LocalSafeL2: anchor}}
						synctest.Wait()
						require.False(t, batcher.espressoResetPending)
					}
				}

				cancel()
				wg.Wait()
				require.Empty(t, batcher.channelMgr.blocks)
				require.Zero(t, batcher.channelMgr.tip)
				require.Equal(t, epoch+1, batcher.espressoClearEpoch, "shutdown must not repeat a completed reset")
				require.False(t, batcher.espressoResetPending)
				require.Empty(t, requests, "shutdown must not start another RPC")
				if phase == "completed" {
					require.Equal(t, []eth.L2BlockRef{anchor}, streamer.positions)
					require.Equal(t, anchor.L1Origin, batcher.channelMgr.l1OriginLastSubmittedChannel)
				} else {
					require.Empty(t, streamer.positions, "shutdown must not invent a re-anchor target")
					require.Zero(t, batcher.channelMgr.l1OriginLastSubmittedChannel)
					if rpcCtx != nil {
						require.ErrorIs(t, rpcCtx.Err(), context.Canceled)
					}
				}
				batcher.espressoRequestResetIfEpochMatches(ctx, epoch+1)
				require.False(t, batcher.espressoResetPending, "a cancelled loading loop must not leave a late request")
				requireEspressoStreamerUnlocked(t, batcher)
			})
		})
	}
}
