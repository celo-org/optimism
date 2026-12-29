package batcher

// Espresso driver tests cover starting and stopping a batcher session and
// creating its streamer, including setup failures and RPC deadlines. Batch
// draining is covered in espresso_loading_test.go; range selection, channel
// reconciliation, and resets are covered in espresso_block_loader_test.go.

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	espressoLightClient "github.com/EspressoSystems/espresso-network/sdks/go/light-client"
	espressoStreamers "github.com/EspressoSystems/espresso-streamers/op"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/dial"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/testutils"
)

// stopRecordingStreamer records calls while delegating to the wrapped streamer.
type stopRecordingStreamer struct {
	espressoStreamer
	stopCalls int
}

func (s *stopRecordingStreamer) Stop() {
	s.stopCalls++
	if s.espressoStreamer != nil {
		s.espressoStreamer.Stop()
	}
}

func (s *stopRecordingStreamer) SetBatchPosition(position eth.L2BlockRef) {
	if s.espressoStreamer != nil {
		s.espressoStreamer.SetBatchPosition(position)
	}
}

func newEspressoLifecycleTestBatcher(t *testing.T) *BatchSubmitter {
	t.Helper()
	batcher, endpoints := setup(t, nil)
	rollupConfig := *batcher.RollupConfig
	rollupConfig.BatchAuthenticatorAddress = testAuthAddr
	batcher.RollupConfig = &rollupConfig
	batcher.Config.NetworkTimeout = time.Second
	batcher.Config.PollInterval = time.Hour
	batcher.Config.Espresso = EspressoBatcherConfig{
		Enabled:                         true,
		PollInterval:                    time.Hour,
		VerifyReceiptMaxBlocks:          10,
		VerifyReceiptSafetyTimeout:      time.Minute,
		VerifyReceiptRetryDelay:         time.Hour,
		VerifyReceiptHeightPollInterval: time.Hour,
	}
	batcher.L1Client = &fakeL1Client{}
	batcher.Txmgr = testutils.NewFakeTxMgr(batcher.Log, common.Address{}, eth.ChainIDFromUInt64(1))
	batcher.Espresso.Client = &contextErrorEspressoClient{}

	backend := newMockAuthBackend(t)
	backend.teeVerifier = common.Address{1}
	batcher.batchAuth = newTestBatchAuthenticator(t, backend)
	lightClient, err := espressoLightClient.NewLightclientCaller(common.Address{2}, backend)
	require.NoError(t, err)
	batcher.Espresso.LightClient = lightClient

	block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(1)})
	// The streamer's anchor lookup only reads the block hash.
	endpoints.ethClient.Mock.On("PayloadByNumber", uint64(1)).Return(&eth.ExecutionPayloadEnvelope{
		ExecutionPayload: &eth.ExecutionPayload{BlockNumber: 1, BlockHash: block.Hash()},
	}, new(error))
	endpoints.rollupClient.Mock.On("SyncStatus").Return(&eth.SyncStatus{
		HeadL1: eth.L1BlockRef{Number: genesisL1Origin},
		LocalSafeL2: eth.L2BlockRef{
			Hash:     block.Hash(),
			Number:   1,
			L1Origin: batcher.RollupConfig.Genesis.L1,
		},
	}, nil)
	return batcher
}

func TestBatchSubmitterEspressoStopStart(t *testing.T) {
	batcher := newEspressoLifecycleTestBatcher(t)

	var previous espressoStreamer
	for range 2 {
		require.NoError(t, batcher.StartBatchSubmitting())
		require.NotNil(t, batcher.espressoSession)
		require.Equal(t, batcher.Config.NetworkTimeout, batcher.espressoSession.submitter.networkTimeout)
		require.Equal(t, batcher.Log, batcher.espressoSession.submitter.logger)
		require.Equal(t, batcher.Metr, batcher.espressoSession.submitter.metr)
		current := batcher.espressoSession.streamer
		require.NotNil(t, current)
		if previous != nil {
			require.NotSame(t, previous, current, "restart must construct a fresh streamer")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = batcher.StopBatchSubmittingIfRunning(ctx)
			current.Stop()
		})
		recorder := &stopRecordingStreamer{espressoStreamer: current}
		batcher.espressoSession.streamer = recorder
		require.True(t, batcher.running)

		require.NoError(t, batcher.StopBatchSubmitting(t.Context()))
		require.Equal(t, 1, recorder.stopCalls, "driver stop must call streamer Stop")
		require.Nil(t, batcher.espressoSession, "driver stop must drop the session")
		require.False(t, batcher.running)
		previous = current
	}
}

// Stopping drops the whole session (streamer, submitter and verifier address),
// so no per-start Espresso state survives into the next start. A zero-value
// Streamer is Stop()-safe, which makes this directly testable.
func TestStopBatchSubmittingDropsEspressoSession(t *testing.T) {
	l := newAuthSubmitter(t)
	l.shutdownCtx, l.cancelShutdownCtx = context.WithCancel(context.Background())
	l.killCtx, l.cancelKillCtx = context.WithCancel(context.Background())
	l.wg = &sync.WaitGroup{}
	l.running = true
	l.espressoSession = &espressoSession{streamer: &espressoStreamers.Streamer{}}

	require.NoError(t, l.StopBatchSubmitting(context.Background()))
	require.Nil(t, l.espressoSession)
}

// stalledAnchorClient exposes the context that NewStreamer passes through the
// L2 adapter, then stalls until that context expires or its parent is canceled.
type stalledAnchorClient struct {
	dial.PayloadSource
	calls chan context.Context
}

func (c *stalledAnchorClient) PayloadByNumber(ctx context.Context, _ uint64) (*eth.ExecutionPayloadEnvelope, error) {
	c.calls <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

type anchorEndpointProvider struct {
	dial.L2EndpointProvider
	client dial.PayloadSource
}

func (p *anchorEndpointProvider) PayloadSource(context.Context) (dial.PayloadSource, error) {
	return p.client, nil
}

func TestSetupEspressoStreamerBoundsAnchorLookup(t *testing.T) {
	batcher := newEspressoLifecycleTestBatcher(t)
	batcher.Config.NetworkTimeout = 20 * time.Millisecond
	calls := make(chan context.Context, 1)
	batcher.EndpointProvider = &anchorEndpointProvider{
		L2EndpointProvider: batcher.EndpointProvider,
		client:             &stalledAnchorClient{calls: calls},
	}
	ctx, cancel := context.WithCancel(t.Context())
	results := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	started := time.Now()
	var streamer *espressoStreamers.Streamer
	go func() {
		defer wg.Done()
		var err error
		streamer, err = batcher.setupEspressoStreamer(ctx)
		results <- err
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
	callCtx := receiveTestValue(t, calls)
	deadline, ok := callCtx.Deadline()
	require.True(t, ok, "the anchor lookup must have a deadline")
	require.False(t, deadline.Before(started.Add(batcher.Config.NetworkTimeout)))
	require.LessOrEqual(t, time.Until(deadline), batcher.Config.NetworkTimeout, "deadline must not exceed the configured timeout")
	require.ErrorIs(t, receiveTestValue(t, results), context.DeadlineExceeded)
	require.NoError(t, ctx.Err(), "the lookup timeout must not cancel its caller")
	require.Nil(t, streamer, "a failed lookup must not return a streamer")
	require.Nil(t, batcher.espressoSession, "a failed lookup must not publish a session")
}

// TestSetupEspressoStreamer_NoAuthenticator guards the nil binding case: the
// streamer filters batches by the BatchAuthenticator address, so without one it
// must fail before it waits for the local-safe head.
func TestSetupEspressoStreamer_NoAuthenticator(t *testing.T) {
	batcher := newEspressoLifecycleTestBatcher(t)
	batcher.batchAuth = nil

	streamer, err := batcher.setupEspressoStreamer(t.Context())
	require.ErrorContains(t, err, "no BatchAuthenticator configured")
	require.Nil(t, streamer)
}

// Startup must anchor to the exact populated local-safe reference at or above
// the configured floor, retrying unavailable heads until timeout or cancellation.
func TestWaitForLocalSafeHead(t *testing.T) {
	anchor := eth.L2BlockRef{
		Hash: common.Hash{10}, Number: 10, ParentHash: common.Hash{9}, Time: 100,
		L1Origin: eth.BlockID{Hash: common.Hash{4}, Number: 4}, SequenceNumber: 2,
	}
	below := anchor
	below.Number--
	zeroHeight := anchor
	zeroHeight.Number = 0

	for _, scenario := range []struct {
		name      string
		floor     uint64
		first     eth.L2BlockRef
		firstErr  error
		want      eth.L2BlockRef
		wantCalls int
		wantErr   error
	}{
		{name: "below floor", floor: 10, first: below, want: anchor, wantCalls: 2},
		{name: "at floor", floor: 10, first: anchor, want: anchor, wantCalls: 1},
		{name: "above floor", floor: 9, first: anchor, want: anchor, wantCalls: 1},
		{name: "zero floor", first: zeroHeight, want: zeroHeight, wantCalls: 1},
		{name: "transient RPC error", floor: 10, firstErr: errors.New("temporary RPC failure"), want: anchor, wantCalls: 2},
		{name: "empty local-safe head", want: anchor, wantCalls: 2},
		{name: "timeout", floor: 10, first: below, wantErr: context.DeadlineExceeded},
		{name: "cancellation", floor: 10, first: below, wantErr: context.Canceled, wantCalls: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				batcher, endpoints := setup(t, nil)
				batcher.Config.NetworkTimeout = time.Second
				batcher.Config.Espresso.CaffeinationHeightL2 = scenario.floor
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				client := &resetTestRollupClient{syncStatus: func(context.Context) (*eth.SyncStatus, error) {
					calls++
					safe, err := scenario.first, scenario.firstErr
					if calls > 1 && scenario.wantErr == nil {
						safe, err = anchor, nil
					}
					if scenario.wantErr == context.Canceled {
						cancel()
					}
					return &eth.SyncStatus{
						HeadL1:      eth.L1BlockRef{Number: genesisL1Origin},
						LocalSafeL2: safe,
					}, err
				}}
				batcher.EndpointProvider = &resetTestEndpointProvider{L2EndpointProvider: endpoints, client: client}
				started := time.Now()

				got, err := batcher.waitForLocalSafeHead(ctx)

				require.Equal(t, scenario.want, got)
				require.ErrorIs(t, err, scenario.wantErr)
				if scenario.wantErr == context.DeadlineExceeded {
					require.Equal(t, espressoAnchorTimeout, time.Since(started))
				} else {
					require.ErrorIs(t, ctx.Err(), scenario.wantErr)
					require.Equal(t, time.Duration(scenario.wantCalls-1)*espressoAnchorRetryInterval, time.Since(started))
				}
				if scenario.wantCalls != 0 {
					require.Equal(t, scenario.wantCalls, calls)
				}
			})
		})
	}
}

// Failed Espresso starts must cancel both contexts and leave no partial session
// or workers, allowing the same batcher to start again after the fault is fixed.
func TestBatchSubmitterEspressoFailedStartRetry(t *testing.T) {
	for _, scenario := range []string{"node sync RPC failure", "TEE verifier lookup failure"} {
		t.Run(scenario, func(t *testing.T) {
			batcher := newEspressoLifecycleTestBatcher(t)
			t.Cleanup(func() { require.NoError(t, batcher.StopBatchSubmittingIfRunning(t.Context())) })
			backend := batcher.batchAuth.backend.(*mockAuthBackend)
			healthyL1 := batcher.L1Client
			rpcErr := errors.New("startup RPC failed")
			if scenario == "node sync RPC failure" {
				batcher.Config.WaitNodeSync = true
				batcher.L1Client = &mockFixedTimeL1Client{err: rpcErr}
			} else {
				backend.callErr = rpcErr
			}

			require.ErrorIs(t, batcher.StartBatchSubmitting(), rpcErr)
			failedShutdown, failedKill, failedWorkers := batcher.shutdownCtx, batcher.killCtx, batcher.wg
			assert.False(t, batcher.running)
			assert.ErrorIs(t, failedShutdown.Err(), context.Canceled)
			assert.ErrorIs(t, failedKill.Err(), context.Canceled)
			require.Nil(t, batcher.espressoSession)
			workersDone := make(chan struct{})
			go func() { failedWorkers.Wait(); close(workersDone) }()
			receiveTestValue(t, workersDone)

			backend.callErr = nil
			batcher.L1Client = healthyL1
			require.NoError(t, batcher.StartBatchSubmitting())
			require.True(t, batcher.running)
			require.NotNil(t, batcher.espressoSession)
			require.NotNil(t, batcher.espressoSession.streamer)
			require.NotEqual(t, failedShutdown.Done(), batcher.shutdownCtx.Done())
			require.NotEqual(t, failedKill.Done(), batcher.killCtx.Done())
			require.NotSame(t, failedWorkers, batcher.wg)
			require.NoError(t, batcher.shutdownCtx.Err())
			require.NoError(t, batcher.killCtx.Err())
			require.Same(t, batcher.shutdownCtx, batcher.espressoSession.submitter.ctx)
			require.Same(t, batcher.wg, batcher.espressoSession.submitter.wg)

			require.NoError(t, batcher.StopBatchSubmitting(t.Context()))
			require.False(t, batcher.running)
			require.Nil(t, batcher.espressoSession)
			require.ErrorIs(t, batcher.shutdownCtx.Err(), context.Canceled)
			require.ErrorIs(t, batcher.killCtx.Err(), context.Canceled)
		})
	}
}
