package batcher

// These tests cover block-range selection, queueing, sync reconciliation, and
// safe-head re-anchoring, RPC recovery, and reset cancellation. Draining is
// covered in espresso_loading_test.go; session lifecycle and setup are covered
// in espresso_driver_test.go.

import (
	"context"
	"errors"
	"math/big"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	espressoClient "github.com/EspressoSystems/espresso-network/sdks/go/client"
	taggedbase64 "github.com/EspressoSystems/espresso-network/sdks/go/tagged-base64"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types/common"
	espressoStreamers "github.com/EspressoSystems/espresso-streamers/op"
	"github.com/ethereum-optimism/optimism/op-batcher/metrics"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	opcrypto "github.com/ethereum-optimism/optimism/op-service/crypto"
	"github.com/ethereum-optimism/optimism/op-service/dial"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/log"
	oplog "github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/signer"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

type reanchorTestStreamer struct {
	espressoStreamer
	positions []eth.L2BlockRef
}

func (s *reanchorTestStreamer) SetBatchPosition(position eth.L2BlockRef) {
	s.positions = append(s.positions, position)
}

// resetTestRollupClient lets reset tests control each RPC response and observe
// the actual RPC context, including caller cancellation.
type resetTestRollupClient struct {
	dial.RollupClientInterface
	syncStatus func(context.Context) (*eth.SyncStatus, error)
}

func (c *resetTestRollupClient) SyncStatus(ctx context.Context) (*eth.SyncStatus, error) {
	return c.syncStatus(ctx)
}

// resetTestEndpointProvider replaces only the rollup client in the usual fixture.
type resetTestEndpointProvider struct {
	dial.L2EndpointProvider
	client dial.RollupClientInterface
}

func (p *resetTestEndpointProvider) RollupClient(context.Context) (dial.RollupClientInterface, error) {
	return p.client, nil
}

type resetTestSyncResult struct {
	status *eth.SyncStatus
	err    error
}

// newResetRPCTest exposes RPC requests and replies without using the network.
// It is called inside a synctest bubble so retries and deadlines use fake time.
func newResetRPCTest(t *testing.T) (*BatchSubmitter, *loadingTestStreamer, <-chan context.Context, chan<- resetTestSyncResult) {
	t.Helper()
	batcher, _ := setup(t, nil)
	batcher.Config.NetworkTimeout = time.Second
	batcher.espressoClearEpoch = 7
	batcher.channelMgr.l1OriginLastSubmittedChannel = eth.BlockID{Number: 30, Hash: common.Hash{30}}
	require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(newMiniL2Block(0))))
	streamer := &loadingTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer}
	requests := make(chan context.Context, 4)
	replies := make(chan resetTestSyncResult)
	client := &resetTestRollupClient{
		syncStatus: func(ctx context.Context) (*eth.SyncStatus, error) {
			select {
			case requests <- ctx:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case result := <-replies:
				return result.status, result.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	batcher.EndpointProvider = &resetTestEndpointProvider{L2EndpointProvider: batcher.EndpointProvider, client: client}
	return batcher, streamer, requests, replies
}

// requirePendingResetState checks that a pending reset releases the streamer lock
// while preserving the fixture's channel-manager block, origin, epoch, and cursor.
func requirePendingResetState(t *testing.T, batcher *BatchSubmitter, streamer *loadingTestStreamer, tip common.Hash, origin eth.BlockID, epoch uint64) {
	t.Helper()
	requireEspressoStreamerUnlocked(t, batcher)
	require.True(t, batcher.espressoResetPending)
	require.Equal(t, tip, batcher.channelMgr.tip)
	require.Len(t, batcher.channelMgr.blocks, 1)
	require.Equal(t, origin, batcher.channelMgr.l1OriginLastSubmittedChannel)
	require.Equal(t, epoch, batcher.espressoClearEpoch)
	require.Empty(t, streamer.positions, "a pending reset must not move the cursor")
}

func newTestBlockLoader(t *testing.T) *BlockLoader {
	return &BlockLoader{
		batcher: &BatchSubmitter{
			DriverSetup: DriverSetup{Log: testlog.Logger(t, log.LevelDebug)},
			degradedLog: oplog.NewRepeatStateLogger(),
		},
	}
}

// op-node has transiently reported sync statuses with individual fields zeroed
// while the rest are populated (see the "LocalSafeL2=0,SafeL2>0" case in
// sync_actions_test.go). The loader must retry rather than treat a zero
// LocalSafeL2 as the queue floor and enqueue the whole pre-caffeination history.
func TestNextBlockRangeZeroStatusFields(t *testing.T) {
	populated := eth.SyncStatus{
		HeadL1:      eth.L1BlockRef{Number: 5, Hash: common.Hash{0x01}},
		CurrentL1:   eth.L1BlockRef{Number: 2, Hash: common.Hash{0x02}},
		LocalSafeL2: eth.L2BlockRef{Number: 104, Hash: common.Hash{0x03}},
		SafeL2:      eth.L2BlockRef{Number: 103, Hash: common.Hash{0x04}},
		UnsafeL2:    eth.L2BlockRef{Number: 109, Hash: common.Hash{0x05}},
	}

	t.Run("fully populated status enqueues from local-safe", func(t *testing.T) {
		loader := newTestBlockLoader(t)
		r, action := loader.nextBlockRange(&populated)
		require.Equal(t, EnqueueBlockAction(ActionEnqueue), action)
		require.Equal(t, inclusiveBlockRange{105, 109}, r)
	})

	zeroings := map[string]func(*eth.SyncStatus){
		"LocalSafeL2": func(s *eth.SyncStatus) { s.LocalSafeL2 = eth.L2BlockRef{} },
		"UnsafeL2":    func(s *eth.SyncStatus) { s.UnsafeL2 = eth.L2BlockRef{} },
		"HeadL1":      func(s *eth.SyncStatus) { s.HeadL1 = eth.L1BlockRef{} },
		"CurrentL1":   func(s *eth.SyncStatus) { s.CurrentL1 = eth.L1BlockRef{} },
	}
	for field, zero := range zeroings {
		t.Run("zero "+field+" retries", func(t *testing.T) {
			status := populated
			zero(&status)
			loader := newTestBlockLoader(t)
			r, action := loader.nextBlockRange(&status)
			require.Equal(t, EnqueueBlockAction(ActionRetry), action)
			require.Equal(t, inclusiveBlockRange{}, r)
			require.Nil(t, loader.prevSyncStatus,
				"a zeroed status must not become the comparison baseline for later ticks")
		})
	}
}

// Reorgs and a safe head beyond the queue request a reset without changing the
// queue; a matching safe head prunes only older entries and retains its anchor.
func TestNextBlockRangeReconcilesQueuedBlocks(t *testing.T) {
	queued := []eth.L2BlockRef{
		{Number: 101, Hash: common.Hash{101}},
		{Number: 102, Hash: common.Hash{102}},
		{Number: 103, Hash: common.Hash{103}},
	}
	for _, scenario := range []struct {
		name       string
		queued     []eth.L2BlockRef
		safe       eth.L2BlockRef
		wantAction EnqueueBlockAction
		wantRange  inclusiveBlockRange
		wantQueue  []eth.L2BlockRef
	}{
		{
			"safe-chain reorg", queued, eth.L2BlockRef{Number: 102, Hash: common.Hash{0xff}},
			ActionReset, inclusiveBlockRange{}, queued,
		},
		{
			"safe head beyond queue", queued[:2], eth.L2BlockRef{Number: 104, Hash: common.Hash{104}},
			ActionReset, inclusiveBlockRange{}, queued[:2],
		},
		{
			"canonical safe head within queue", queued, queued[1],
			ActionEnqueue, inclusiveBlockRange{104, 105}, queued[1:],
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			loader := newTestBlockLoader(t)
			loader.queuedBlocks = append([]eth.L2BlockRef(nil), scenario.queued...)
			status := &eth.SyncStatus{
				HeadL1:      eth.L1BlockRef{Number: 50},
				CurrentL1:   eth.L1BlockRef{Number: 49},
				LocalSafeL2: scenario.safe,
				UnsafeL2:    eth.L2BlockRef{Number: 105, Hash: common.Hash{105}},
			}

			r, action := loader.nextBlockRange(status)

			require.Equal(t, scenario.wantAction, action)
			require.Equal(t, scenario.wantRange, r)
			require.Equal(t, scenario.wantQueue, loader.queuedBlocks)
			require.Same(t, status, loader.prevSyncStatus)
		})
	}
}

// A wrong-parent block must clear queue-local history and request consumer
// recovery without submitting it; only the loading owner clears and re-anchors.
func TestEnqueueBlocksReorgClearsState(t *testing.T) {
	batcher, endpoints := setup(t, nil)
	batcher.Config.NetworkTimeout = time.Second
	factory, address, err := opcrypto.ChainSignerFactoryFromConfig(batcher.Log,
		"0000000000000000000000000000000000000000000000000000000000000001",
		"", "", signer.CLIConfig{})
	require.NoError(t, err)
	batcher.Espresso.ChainSigner = factory(batcher.RollupConfig.L2ChainID, address)

	var submissions atomic.Int64
	submitter, _ := newControlledSubmitter(t, &controlledEspressoClient{
		submit: func(context.Context, espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error) {
			submissions.Add(1)
			// Finish any admitted job immediately; receipt retries are outside
			// this test's scope.
			return nil, espressoClient.ErrPermanent
		},
	})
	streamer := &reanchorTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer, submitter: submitter}
	const initialEpoch = uint64(7)
	batcher.espressoClearEpoch = initialEpoch

	safe := eth.L2BlockRef{
		Number:   100,
		Hash:     common.Hash{0x10},
		L1Origin: eth.BlockID{Number: 50, Hash: common.Hash{0x50}},
	}
	orphaned := newMiniL2BlockWithChainIDAndNumberParent(0, batcher.RollupConfig.L2ChainID, big.NewInt(101), safe.Hash)
	require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(orphaned)))
	loader := &BlockLoader{
		batcher:        batcher,
		queuedBlocks:   []eth.L2BlockRef{{Number: 101, Hash: orphaned.Hash()}},
		prevSyncStatus: &eth.SyncStatus{LocalSafeL2: safe},
	}
	// This otherwise valid block extends a replacement for our queued tip.
	mismatching := newMiniL2BlockWithChainIDAndNumberParent(0, batcher.RollupConfig.L2ChainID, big.NewInt(102), common.Hash{0xff})
	endpoints.ethClient.ExpectPayloadByNumber(mismatching.NumberU64(), blockAsPayloadEnv(t, mismatching), nil)
	endpoints.rollupClient.ExpectSyncStatus(&eth.SyncStatus{
		HeadL1:      eth.L1BlockRef{Number: 60},
		LocalSafeL2: safe,
	}, nil)

	loader.EnqueueBlocks(t.Context(), inclusiveBlockRange{102, 102}, initialEpoch)
	// Join any incorrectly admitted job before checking the submission count.
	waitEspressoGroup(t, submitter)

	require.Empty(t, loader.queuedBlocks, "the reorg must discard the queued fork")
	require.Nil(t, loader.prevSyncStatus, "the reorg must discard the old sync-status baseline")
	require.True(t, batcher.espressoResetPending)
	require.Len(t, batcher.channelMgr.blocks, 1, "queueing must not clear consumer state")
	require.Equal(t, initialEpoch, batcher.espressoClearEpoch)
	require.Empty(t, streamer.positions)
	require.True(t, batcher.espressoResetIfPending(t.Context()))
	require.Empty(t, batcher.channelMgr.blocks)
	require.Zero(t, batcher.channelMgr.tip)
	require.Equal(t, safe.L1Origin, batcher.channelMgr.l1OriginLastSubmittedChannel)
	require.Equal(t, initialEpoch+1, batcher.espressoClearEpoch, "the reset must invalidate stale loading snapshots")
	require.Equal(t, []eth.L2BlockRef{safe}, streamer.positions)
	require.Zero(t, submissions.Load(), "the mismatching block must not be submitted")

	// Prove the exact fetched block can convert, sign, and reach a live client
	// when the loader's parent check is bypassed.
	require.NoError(t, batcher.queueBlockToEspresso(t.Context(), mismatching))
	waitEspressoGroup(t, submitter)
	require.EqualValues(t, 1, submissions.Load())
}

// espressoSyncChannelManager must report an out-of-sync status so that
// espressoBatchLoadingLoop skips draining against an untrustworthy local-safe
// floor: with LocalSafeL2 zeroed, the stale-batch re-anchor check in the drain
// loop never fires and already-derived blocks would be republished.
func TestEspressoSyncChannelManagerReportsOutOfSync(t *testing.T) {
	newTestSubmitter := func(t *testing.T) *BatchSubmitter {
		lgr := testlog.Logger(t, log.LevelDebug)
		return &BatchSubmitter{
			DriverSetup:     DriverSetup{Log: lgr},
			channelMgr:      NewChannelManager(lgr, metrics.NoopMetrics, ChannelConfig{}, &rollup.Config{}),
			degradedLog:     oplog.NewRepeatStateLogger(),
			espressoSession: &espressoSession{streamer: &reanchorTestStreamer{}},
		}
	}

	populated := eth.SyncStatus{
		HeadL1:      eth.L1BlockRef{Number: 5, Hash: common.Hash{0x01}},
		CurrentL1:   eth.L1BlockRef{Number: 2, Hash: common.Hash{0x02}},
		LocalSafeL2: eth.L2BlockRef{Number: 104, Hash: common.Hash{0x03}},
		SafeL2:      eth.L2BlockRef{Number: 103, Hash: common.Hash{0x04}},
		UnsafeL2:    eth.L2BlockRef{Number: 109, Hash: common.Hash{0x05}},
	}

	t.Run("fully populated status is in sync", func(t *testing.T) {
		l := newTestSubmitter(t)
		require.False(t, l.espressoSyncChannelManager(&populated, 0))
		require.Equal(t, populated.CurrentL1, l.prevCurrentL1)
	})

	t.Run("zeroed LocalSafeL2 is out of sync", func(t *testing.T) {
		l := newTestSubmitter(t)
		status := populated
		status.LocalSafeL2 = eth.L2BlockRef{}
		require.True(t, l.espressoSyncChannelManager(&status, 0))
		require.Zero(t, l.prevCurrentL1,
			"an out-of-sync status must not advance the CurrentL1 baseline")
	})

	t.Run("reversed CurrentL1 is out of sync", func(t *testing.T) {
		l := newTestSubmitter(t)
		l.prevCurrentL1 = eth.L1BlockRef{Number: 3, Hash: common.Hash{0x06}}
		require.True(t, l.espressoSyncChannelManager(&populated, 0))
	})
}

func TestEspressoSyncChannelManagerRejectsStaleEpoch(t *testing.T) {
	l, _ := setup(t, nil)
	block := newMiniL2BlockWithChainIDAndNumberParent(0, l.RollupConfig.L2ChainID, big.NewInt(20), common.Hash{})
	require.NoError(t, l.channelMgr.AddL2Block(mustPayloadFromGeth(block)))
	streamer := &reanchorTestStreamer{}
	l.espressoSession = &espressoSession{streamer: streamer}
	l.espressoClearEpoch = 1
	l.prevCurrentL1 = eth.L1BlockRef{Number: 5}
	status := &eth.SyncStatus{
		HeadL1:      eth.L1BlockRef{Number: 6},
		CurrentL1:   eth.L1BlockRef{Number: 6},
		LocalSafeL2: eth.L2BlockRef{Number: 1, L1Origin: eth.BlockID{Number: 4}},
		UnsafeL2:    eth.L2BlockRef{Number: 21},
	}

	// This old safe head would clear the nonempty manager if the epoch were
	// ignored. A stale snapshot must leave both state and its baseline intact.
	require.True(t, l.espressoSyncChannelManager(status, 0))
	require.Equal(t, eth.L1BlockRef{Number: 5}, l.prevCurrentL1)
	require.Equal(t, 1, l.channelMgr.blocks.Len())
	require.Equal(t, block.Hash(), l.channelMgr.blocks[0].Hash())
	require.Empty(t, streamer.positions)

	// A snapshot taken in the current epoch can reconcile normally.
	require.False(t, l.espressoSyncChannelManager(status, 1))
	require.Equal(t, status.CurrentL1, l.prevCurrentL1)
	require.Zero(t, l.channelMgr.blocks.Len())
	require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
}

// clearState must not clear the channel manager unless the streamer re-anchor
// target is already in hand: espressoReanchorTarget reporting ok=false makes
// the caller retry the whole clear instead of performing it partially, which
// would leave an emptied channel manager with the streamer at its old cursor.
func TestEspressoReanchorTarget(t *testing.T) {
	newReanchorSubmitter := func(t *testing.T, session *espressoSession) (*BatchSubmitter, *mockL2EndpointProvider) {
		ep := newEndpointProvider()
		return &BatchSubmitter{
			DriverSetup: DriverSetup{
				Log:              testlog.Logger(t, log.LevelDebug),
				Config:           BatcherConfig{NetworkTimeout: time.Second},
				EndpointProvider: ep,
			},
			espressoSession: session,
		}, ep
	}

	t.Run("no session needs no target", func(t *testing.T) {
		l, _ := newReanchorSubmitter(t, nil)
		target, ok := l.espressoReanchorTarget(t.Context())
		require.True(t, ok)
		require.Nil(t, target)
	})

	t.Run("sync status failure blocks the clear", func(t *testing.T) {
		l, ep := newReanchorSubmitter(t, &espressoSession{streamer: &espressoStreamers.Streamer{}})
		ep.rollupClient.ExpectSyncStatus(nil, errors.New("transient RPC failure"))
		target, ok := l.espressoReanchorTarget(t.Context())
		require.False(t, ok)
		require.Nil(t, target)
	})

	t.Run("zeroed LocalSafeL2 blocks the clear", func(t *testing.T) {
		l, ep := newReanchorSubmitter(t, &espressoSession{streamer: &espressoStreamers.Streamer{}})
		ep.rollupClient.ExpectSyncStatus(&eth.SyncStatus{
			HeadL1: eth.L1BlockRef{Number: 5, Hash: common.Hash{0x01}},
		}, nil)
		target, ok := l.espressoReanchorTarget(t.Context())
		require.False(t, ok)
		require.Nil(t, target)
	})

	t.Run("populated status yields the local-safe target", func(t *testing.T) {
		l, ep := newReanchorSubmitter(t, &espressoSession{streamer: &espressoStreamers.Streamer{}})
		localSafe := eth.L2BlockRef{Number: 104, Hash: common.Hash{0x03}}
		ep.rollupClient.ExpectSyncStatus(&eth.SyncStatus{
			HeadL1:      eth.L1BlockRef{Number: 5, Hash: common.Hash{0x01}},
			LocalSafeL2: localSafe,
		}, nil)
		target, ok := l.espressoReanchorTarget(t.Context())
		require.True(t, ok)
		require.NotNil(t, target)
		require.Equal(t, localSafe, *target)
	})
}

// A clear must derive its channel origin and cursor from the same sync snapshot,
// including session-free startup and the genesis-origin fallback.
func TestEspressoClearStateUsesOneSyncSnapshot(t *testing.T) {
	origin := eth.BlockID{Number: 7, Hash: common.Hash{7}}
	localSafe := eth.L2BlockRef{Number: 10, Hash: common.Hash{10}, L1Origin: origin}
	for _, scenario := range []struct {
		name      string
		session   bool
		localSafe eth.L2BlockRef
	}{
		{name: "active session", session: true, localSafe: localSafe},
		{name: "active session at genesis origin", session: true, localSafe: eth.L2BlockRef{Number: 10, Hash: common.Hash{10}}},
		{name: "no session", localSafe: localSafe},
		{name: "no session before local-safe head", localSafe: eth.L2BlockRef{}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			batcher, endpoints := setup(t, nil)
			batcher.Config.NetworkTimeout = time.Second
			streamer := &reanchorTestStreamer{}
			if scenario.session {
				batcher.espressoSession = &espressoSession{streamer: streamer}
			}
			endpoints.rollupClient.ExpectSyncStatus(&eth.SyncStatus{
				HeadL1:      eth.L1BlockRef{Number: 20},
				LocalSafeL2: scenario.localSafe,
			}, nil)
			require.NoError(t, batcher.channelMgr.AddL2Block(mustPayloadFromGeth(newMiniL2Block(0))))

			batcher.clearState(t.Context())

			wantOrigin := scenario.localSafe.L1Origin
			if wantOrigin.Number == 0 {
				wantOrigin = batcher.RollupConfig.Genesis.L1
			}
			require.Equal(t, wantOrigin, batcher.channelMgr.l1OriginLastSubmittedChannel)
			require.Zero(t, batcher.channelMgr.blocks.Len())
			require.Zero(t, batcher.channelMgr.tip)
			require.EqualValues(t, 1, batcher.espressoClearEpoch)
			if scenario.session {
				require.Equal(t, []eth.L2BlockRef{scenario.localSafe}, streamer.positions)
			}
			endpoints.rollupClient.AssertNumberOfCalls(t, "SyncStatus", 1)
		})
	}
}

// RPC errors, empty safe heads, and RPC deadlines must preserve the old state
// while reset retries. The first valid response must clear and re-anchor together.
func TestEspressoClearStateRetriesWithoutPartialReset(t *testing.T) {
	for _, failure := range []string{"RPC error", "zero local-safe head", "RPC deadline"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				batcher, streamer, requests, replies := newResetRPCTest(t)
				oldTip := batcher.channelMgr.tip
				oldOrigin := batcher.channelMgr.l1OriginLastSubmittedChannel
				oldEpoch := batcher.espressoClearEpoch
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				done := make(chan struct{})
				go func() {
					defer close(done)
					batcher.clearState(ctx)
				}()
				defer func() { cancel(); <-done }()

				rpcCtx := <-requests
				synctest.Wait()
				requirePendingResetState(t, batcher, streamer, oldTip, oldOrigin, oldEpoch)

				switch failure {
				case "RPC deadline":
					time.Sleep(batcher.Config.NetworkTimeout)
				case "zero local-safe head":
					replies <- resetTestSyncResult{status: &eth.SyncStatus{HeadL1: eth.L1BlockRef{Number: 60}}}
				default:
					replies <- resetTestSyncResult{err: errors.New("temporary RPC failure")}
				}
				synctest.Wait()
				if failure == "RPC deadline" {
					require.ErrorIs(t, rpcCtx.Err(), context.DeadlineExceeded)
					require.NoError(t, ctx.Err(), "an RPC deadline must not cancel the whole reset")
				}
				requireEspressoStreamerUnlocked(t, batcher)
				require.True(t, batcher.espressoResetPending)
				status := &eth.SyncStatus{
					HeadL1:    eth.L1BlockRef{Number: 60},
					CurrentL1: eth.L1BlockRef{Number: 60},
					LocalSafeL2: eth.L2BlockRef{
						Number: 100, Hash: common.Hash{100},
						L1Origin: eth.BlockID{Number: 50, Hash: common.Hash{50}},
					},
					UnsafeL2: eth.L2BlockRef{Number: 101, Hash: common.Hash{101}},
				}
				require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(ctx, status, oldEpoch))
				require.True(t, batcher.espressoSyncChannelManager(status, oldEpoch))
				require.Zero(t, streamer.peekCalls, "loading must stay paused between reset retries")
				require.Zero(t, batcher.prevCurrentL1, "pending reset must exclude reconciliation")
				requirePendingResetState(t, batcher, streamer, oldTip, oldOrigin, oldEpoch)

				// Advance the real retry ticker without waiting five wall-clock seconds.
				time.Sleep(5 * time.Second)
				<-requests
				replies <- resetTestSyncResult{status: status}
				<-done

				require.Empty(t, batcher.channelMgr.blocks)
				require.Zero(t, batcher.channelMgr.tip)
				require.Equal(t, status.LocalSafeL2.L1Origin, batcher.channelMgr.l1OriginLastSubmittedChannel)
				require.Equal(t, []eth.L2BlockRef{status.LocalSafeL2}, streamer.positions)
				require.Equal(t, oldEpoch+1, batcher.espressoClearEpoch)
				require.False(t, batcher.espressoResetPending)
				require.Empty(t, requests, "the reset must succeed on its first retry")
				requireEspressoStreamerUnlocked(t, batcher)
			})
		})
	}
}

// Cancelling a reset during its RPC or retry wait must release exclusion and
// invalidate stale snapshots without inventing a re-anchor target.
func TestEspressoClearStateCancellationReleasesStreamer(t *testing.T) {
	for _, phase := range []string{"during RPC", "between retries"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				batcher, streamer, requests, replies := newResetRPCTest(t)
				oldTip := batcher.channelMgr.tip
				oldOrigin := batcher.channelMgr.l1OriginLastSubmittedChannel
				oldEpoch := batcher.espressoClearEpoch
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				done := make(chan struct{})
				go func() {
					defer close(done)
					batcher.clearState(ctx)
				}()
				defer func() { cancel(); <-done }()

				rpcCtx := <-requests
				if phase == "between retries" {
					replies <- resetTestSyncResult{err: errors.New("temporary RPC failure")}
				}
				synctest.Wait()
				requirePendingResetState(t, batcher, streamer, oldTip, oldOrigin, oldEpoch)

				cancel()
				<-done
				if phase == "during RPC" {
					require.ErrorIs(t, rpcCtx.Err(), context.Canceled)
				}
				require.Empty(t, batcher.channelMgr.blocks)
				require.Zero(t, batcher.channelMgr.tip)
				require.Zero(t, batcher.channelMgr.l1OriginLastSubmittedChannel)
				require.Equal(t, oldEpoch+1, batcher.espressoClearEpoch, "cancellation must invalidate stale snapshots")
				require.False(t, batcher.espressoResetPending)
				require.Empty(t, streamer.positions, "cancellation must not invent a re-anchor target")
				require.Empty(t, requests, "cancellation must stop retries")
				requireEspressoStreamerUnlocked(t, batcher)
			})
		})
	}
}

// A fetch failure preserves queued work and stops the range; the next range
// resumes at the failed height without resubmitting its successful prefix.
func TestEnqueueBlocksResumesAfterFetchFailure(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	factory, address, err := opcrypto.ChainSignerFactoryFromConfig(batcher.Log,
		"0000000000000000000000000000000000000000000000000000000000000001", "", "", signer.CLIConfig{})
	require.NoError(t, err)
	batcher.Espresso.ChainSigner = factory(batcher.RollupConfig.L2ChainID, address)

	var submissions atomic.Int64
	submitter, _ := newControlledSubmitter(t, &controlledEspressoClient{
		submit: func(_ context.Context, tx espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error) {
			submissions.Add(1)
			commitment := tx.Commit()
			return taggedbase64.New("TX", commitment[:])
		},
		receipt: func(context.Context, *espressoCommon.TaggedBase64) (espressoCommon.TransactionQueryData, error) {
			return espressoCommon.TransactionQueryData{}, nil
		},
	})
	streamer := &reanchorTestStreamer{}
	batcher.espressoSession = &espressoSession{streamer: streamer, submitter: submitter}

	blocks := make([]*types.Block, 4)
	refs := make([]eth.L2BlockRef, len(blocks))
	parent := status.LocalSafeL2.Hash
	for i := range blocks {
		blocks[i] = newMiniL2BlockWithChainIDAndNumberParent(0, batcher.RollupConfig.L2ChainID,
			big.NewInt(int64(11+i)), parent)
		refs[i], err = derive.L2BlockToBlockRef(batcher.RollupConfig, blocks[i])
		require.NoError(t, err)
		parent = blocks[i].Hash()
	}
	status.UnsafeL2 = refs[3]
	loader := &BlockLoader{batcher: batcher, queuedBlocks: []eth.L2BlockRef{refs[0]}, prevSyncStatus: status}
	for _, wantQueued := range []int{2, 4} {
		start := len(loader.queuedBlocks)
		// Only register the successful prefix for this attempt, so fetching
		// height 14 early or resubmitting height 12 is an unexpected RPC call.
		for i := start; i < wantQueued; i++ {
			endpoints.ethClient.ExpectPayloadByNumber(blocks[i].NumberU64(), blockAsPayloadEnv(t, blocks[i]), nil)
		}
		if wantQueued == 2 {
			endpoints.ethClient.ExpectPayloadByNumber(blocks[2].NumberU64(), nil, errors.New("transient fetch failure"))
		}
		next, action := loader.nextBlockRange(status)
		require.Equal(t, EnqueueBlockAction(ActionEnqueue), action)
		require.Equal(t, inclusiveBlockRange{refs[start].Number, 14}, next)
		loader.EnqueueBlocks(t.Context(), next, 0)
		waitEspressoGroup(t, submitter)

		require.Equal(t, refs[:wantQueued], loader.queuedBlocks)
		require.Same(t, status, loader.prevSyncStatus)
		require.EqualValues(t, wantQueued-1, submissions.Load(), "queued blocks must be submitted exactly once")
		require.Zero(t, batcher.espressoClearEpoch)
		require.Empty(t, streamer.positions)
		endpoints.ethClient.AssertExpectations(t)
	}
}
