package batcher

// Espresso driver tests cover starting and stopping a batcher session and
// creating its streamer, including admission checks, setup failures and RPC
// deadlines. Batch draining is covered in espresso_loading_test.go; range selection, channel
// reconciliation, and resets are covered in espresso_block_loader_test.go.

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	espressoLightClient "github.com/EspressoSystems/espresso-network/sdks/go/light-client"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	v0_3 "github.com/EspressoSystems/espresso-network/sdks/go/types/v0/v0_3"
	espressoStreamers "github.com/EspressoSystems/espresso-streamers/op"
	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/bigs"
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
		Enabled:                    true,
		PollInterval:               time.Hour,
		VerifyReceiptMaxBlocks:     10,
		VerifyReceiptSafetyTimeout: time.Minute,
		VerifyReceiptRetryDelay:    time.Hour,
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

func encodeSignedEspressoBatch(t *testing.T, batch *derivation.EspressoBatch, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	encoded, err := rlp.EncodeToBytes(batch)
	require.NoError(t, err)
	signature, err := crypto.Sign(crypto.Keccak256(encoded), key)
	require.NoError(t, err)
	return append(signature, encoded...)
}

// Each height request follows the previous range's processing, so the test can
// inspect the real SDK cache before allowing the next payload to arrive.
type stagedStreamerClient struct {
	contextErrorEspressoClient
	heights  chan chan uint64
	payloads []espressoCommon.Transaction
}

func (c *stagedStreamerClient) FetchLatestBlockHeight(ctx context.Context) (uint64, error) {
	reply := make(chan uint64, 1)
	select {
	case c.heights <- reply:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case height := <-reply:
		return height, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (c *stagedStreamerClient) FetchNamespaceTransactionsInRange(_ context.Context, from, until, _ uint64) ([]espressoCommon.NamespaceTransactionsRangeData, error) {
	if from > until || until > uint64(len(c.payloads)) {
		return nil, fmt.Errorf("unexpected HotShot range [%d, %d)", from, until)
	}
	var blocks []espressoCommon.NamespaceTransactionsRangeData
	for _, payload := range c.payloads[from:until] {
		blocks = append(blocks, espressoCommon.NamespaceTransactionsRangeData{Transactions: []espressoCommon.Transaction{payload}})
	}
	return blocks, nil
}

func (*stagedStreamerClient) FetchHeadersByRange(_ context.Context, from, until uint64) ([]espressoCommon.HeaderImpl, error) {
	var headers []espressoCommon.HeaderImpl
	for height := from; height < until; height++ {
		headers = append(headers, espressoCommon.HeaderImpl{Header: &v0_3.Header{
			Height: height, L1Finalized: &espressoCommon.L1BlockInfo{Number: genesisL1Origin},
		}})
	}
	return headers, nil
}

type streamerValidationL1Client struct {
	*fakeL1Client
	*mockAuthBackend
	origin *types.Header
}

func (c *streamerValidationL1Client) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return c.origin, nil
}

// Admission accepts recognized transaction encodings and rejects proven faults,
// while retaining ambiguous L1-info and ErrTxTypeNotSupported failures.
func TestEspressoBatchAdmissionRejectsMalformedEncoding(t *testing.T) {
	unsupported := hexutil.Bytes{0x7f, 0xc0}
	var tx types.Transaction
	require.ErrorIs(t, tx.UnmarshalBinary(unsupported), types.ErrTxTypeNotSupported)
	valid, err := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1), Gas: 21_016,
		GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(100), To: &common.Address{1}, Data: []byte{0x01}}).MarshalBinary()
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	for _, scenario := range []struct {
		name      string
		ambiguous bool
		txs       []hexutil.Bytes
		mutate    func(*derivation.EspressoBatch)
		wantErr   string
	}{
		{name: "valid"},
		{name: "valid nonempty transaction encoding", txs: []hexutil.Bytes{valid}},
		{name: "ambiguous L1-info", ambiguous: true},
		{name: "unsupported transaction", txs: []hexutil.Bytes{unsupported}},
		{name: "unsupported transaction and ambiguous L1-info", ambiguous: true, txs: []hexutil.Bytes{unsupported}},
		{name: "malformed transaction and ambiguous L1-info", ambiguous: true, txs: []hexutil.Bytes{{0x01}}, wantErr: "could not decode tx"},
		{name: "unsupported transaction before malformed transaction", txs: []hexutil.Bytes{unsupported, {0x01}}, wantErr: "could not decode tx 1"},
		{name: "inconsistent parent with unsupported transaction", ambiguous: true, txs: []hexutil.Bytes{unsupported},
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.ParentHash = common.Hash{0xff} }, wantErr: "parent hash"},
		{name: "inconsistent timestamp", ambiguous: true,
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.Timestamp++ }, wantErr: "timestamp"},
		{name: "nondeposit first transaction", ambiguous: true,
			mutate: func(batch *derivation.EspressoBatch) { batch.L1InfoDeposit = types.NewTx(&types.DynamicFeeTx{}) }, wantErr: "first transaction"},
		{name: "inconsistent epoch number",
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.EpochNum++ }, wantErr: "epoch"},
		{name: "inconsistent epoch hash",
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.EpochHash = common.Hash{0xff} }, wantErr: "epoch"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			batcher, _, status := newEspressoLoadingTestBatcher(t)
			batch, _ := newEspressoLoadingBatch(t, batcher, 12, status.LocalSafeL2.Hash)
			if scenario.ambiguous {
				batch.L1InfoDeposit = types.NewTx(&types.DepositTx{Data: []byte{0x01}})
			}
			if scenario.txs != nil {
				batch.Batch.Transactions = scenario.txs
			}
			if scenario.mutate != nil {
				scenario.mutate(batch)
			}

			decoded, err := batcher.unmarshalEspressoBatch(encodeSignedEspressoBatch(t, batch, key), 123)
			if scenario.wantErr != "" {
				require.ErrorContains(t, err, scenario.wantErr)
				require.Nil(t, decoded, "proven malformed data must not reach the SDK cache")
			} else {
				require.NoError(t, err)
				require.NotNil(t, decoded, "an unsupported format is not proof of invalidity")
				require.Equal(t, batch.Batch, decoded.Batch)
			}
		})
	}
}

// A malformed candidate must not occupy the cache key of a later eligible entry;
// real SDK polling then loads that entry and its child without skipping a height.
func TestEspressoStreamerRejectsMalformedBatchBeforeCaching(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	batch12, block12 := newEspressoLoadingBatch(t, batcher, 12, block11.Hash())
	batch13, block13 := newEspressoLoadingBatch(t, batcher, 13, block12.Hash())
	malformed12 := *batch12
	malformed12.Batch.Transactions = []hexutil.Bytes{{0x01}}
	require.Equal(t, batch12.Hash(), malformed12.Hash(), "the malformed and later eligible entries share the SDK cache key")

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	client := &stagedStreamerClient{heights: make(chan chan uint64)}
	for _, batch := range []*derivation.EspressoBatch{&malformed12, batch12, batch13} {
		client.payloads = append(client.payloads, espressoCommon.Transaction{
			Namespace: bigs.Uint64Strict(batcher.RollupConfig.L2ChainID), Payload: encodeSignedEspressoBatch(t, batch, key),
		})
	}
	batcher.Espresso.Client = client
	backend := newMockAuthBackend(t)
	backend.espressoBatcher = crypto.PubkeyToAddress(key.PublicKey)
	batcher.batchAuth = newTestBatchAuthenticator(t, backend)
	batcher.Espresso.LightClient, err = espressoLightClient.NewLightclientCaller(common.Address{2}, backend)
	require.NoError(t, err)
	origin := types.NewBlock(&types.Header{
		BaseFee: big.NewInt(10), Difficulty: common.Big0, Number: big.NewInt(100),
	}, nil, nil, trie.NewStackTrie(nil), types.DefaultBlockConfig).Header()
	require.Equal(t, batch12.Batch.EpochHash, origin.Hash())
	batcher.L1Client = &streamerValidationL1Client{fakeL1Client: &fakeL1Client{}, mockAuthBackend: backend, origin: origin}
	status.LocalSafeL2 = eth.L2BlockRef{Number: 11, Hash: block11.Hash(), L1Origin: batch12.L1Origin()}
	status.UnsafeL2 = eth.L2BlockRef{Number: 13, Hash: block13.Hash()}
	status.FinalizedL1 = eth.L1BlockRef{Number: genesisL1Origin, Hash: common.Hash{123}}
	endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil)
	endpoints.ethClient.Mock.On("BlockByNumber", big.NewInt(11)).Return(block11, nil)

	ctx, cancel := context.WithCancel(t.Context())
	streamer, err := batcher.setupEspressoStreamer(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); streamer.Stop() })
	batcher.espressoSession = &espressoSession{streamer: streamer}
	require.NoError(t, streamer.Start(ctx))
	request := receiveTestValue(t, client.heights)
	request <- 1
	request = receiveTestValue(t, client.heights)
	require.Nil(t, streamer.Peek(ctx), "malformed block 12 must not enter the SDK cache")
	require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(ctx, status, 0))
	require.Empty(t, batcher.channelMgr.blocks)

	for i, block := range []*types.Block{block12, block13} {
		request <- uint64(i + 2)
		request = receiveTestValue(t, client.heights)
		require.Equal(t, espressoLoadAdded, batcher.espressoLoadBatch(ctx, status, 0), "each eligible entry must load its original L2 height")
		require.Equal(t, block.Hash(), batcher.channelMgr.tip)
	}
	require.Len(t, batcher.channelMgr.blocks, 2)
	require.Equal(t, block12.Hash(), batcher.channelMgr.blocks[0].Hash())
	require.Equal(t, block13.Hash(), batcher.channelMgr.blocks[1].Hash())
	require.Zero(t, batcher.espressoClearEpoch, "malformed input must not trigger resets")
	requireEspressoStreamerUnlocked(t, batcher)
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
