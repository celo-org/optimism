package batcher

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdkclient "github.com/EspressoSystems/espresso-network/sdks/go/client"
	taggedbase64 "github.com/EspressoSystems/espresso-network/sdks/go/tagged-base64"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/espresso"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	opcrypto "github.com/ethereum-optimism/optimism/op-service/crypto"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
	txmgrmocks "github.com/ethereum-optimism/optimism/op-service/txmgr/mocks"
)

// contextErrorEspressoClient optionally blocks so tests can inspect the context
// supplied by the real call site. Without calls it fails immediately for lifecycle tests.
type contextErrorEspressoClient struct{ calls chan context.Context }

func (c *contextErrorEspressoClient) sdkContextError(ctx context.Context) error {
	if c.calls == nil {
		return sdkclient.ErrEphemeral
	}
	c.calls <- ctx
	<-ctx.Done()
	return fmt.Errorf("%w: %v", sdkclient.ErrEphemeral, ctx.Err()) //nolint:errorlint // Match the SDK's formatted context error.
}
func (c *contextErrorEspressoClient) SubmitTransaction(ctx context.Context, _ espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error) {
	return nil, c.sdkContextError(ctx)
}
func (c *contextErrorEspressoClient) FetchTransactionByHash(ctx context.Context, _ *espressoCommon.TaggedBase64) (espressoCommon.TransactionQueryData, error) {
	return espressoCommon.TransactionQueryData{}, c.sdkContextError(ctx)
}
func (c *contextErrorEspressoClient) FetchLatestBlockHeight(ctx context.Context) (uint64, error) {
	return 0, c.sdkContextError(ctx)
}
func (c *contextErrorEspressoClient) FetchNamespaceTransactionsInRange(ctx context.Context, _, _, _ uint64) ([]espressoCommon.NamespaceTransactionsRangeData, error) {
	return nil, c.sdkContextError(ctx)
}
func (c *contextErrorEspressoClient) FetchHeadersByRange(ctx context.Context, _, _ uint64) ([]espressoCommon.HeaderImpl, error) {
	return nil, c.sdkContextError(ctx)
}

func receiveTestValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test value")
		var zero T
		return zero
	}
}

// testEspressoCallContexts checks the configured budget, earlier caller deadlines,
// and caller cancellation. start returns a function that waits for the call to finish.
func testEspressoCallContexts(t *testing.T, start func(*testing.T, context.Context, time.Duration, chan context.Context) func(error)) {
	t.Helper()
	for _, scenario := range []string{"timeout", "caller deadline", "caller cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			timeout := 20 * time.Millisecond
			ctx, cancel := context.WithCancel(t.Context())
			if scenario == "caller deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			if scenario != "timeout" {
				timeout = time.Minute
			}
			expectedErr := context.DeadlineExceeded
			if scenario == "caller cancellation" {
				expectedErr = context.Canceled
			}
			calls := make(chan context.Context, 1)
			var wait func(error)
			t.Cleanup(func() {
				cancel()
				if wait != nil {
					wait(expectedErr)
				}
			})
			started := time.Now()
			wait = start(t, ctx, timeout, calls)
			callCtx := receiveTestValue(t, calls)
			deadline, ok := callCtx.Deadline()
			require.True(t, ok)
			if scenario == "caller deadline" {
				parentDeadline, _ := ctx.Deadline()
				require.Equal(t, parentDeadline, deadline)
			} else {
				require.False(t, deadline.Before(started.Add(timeout)), "call must receive the full configured budget")
				require.LessOrEqual(t, time.Until(deadline), timeout)
			}
			if scenario == "caller cancellation" {
				cancel()
			}
			receiveTestValue(t, callCtx.Done())
			require.ErrorIs(t, callCtx.Err(), expectedErr)
			if scenario == "timeout" {
				require.NoError(t, ctx.Err(), "request timeout must not cancel the parent context")
			}
		})
	}
}

func testEspressoWorkerContexts(t *testing.T, start func(*testing.T, *espressoTransactionSubmitter)) {
	t.Helper()
	testEspressoCallContexts(t, func(t *testing.T, ctx context.Context, timeout time.Duration, calls chan context.Context) func(error) {
		s := NewEspressoTransactionSubmitter(WithContext(ctx),
			WithEspressoSubmissionClient(&contextErrorEspressoClient{calls: calls}),
			WithEspressoNetworkTimeout(timeout), WithVerifyReceiptRetryDelay(time.Hour))
		start(t, s)
		return func(error) { s.wg.Wait() }
	})
}

func TestEspressoSubmitContexts(t *testing.T) {
	testEspressoWorkerContexts(t, func(t *testing.T, s *espressoTransactionSubmitter) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.submitToEspresso(s.ctx, &espressoCommon.Transaction{})
		}()
	})
}

func TestEspressoVerifyContexts(t *testing.T) {
	testEspressoWorkerContexts(t, func(t *testing.T, s *espressoTransactionSubmitter) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.confirmReceipt(s.ctx, new(espressoCommon.TaggedBase64), true)
		}()
	})
}

func TestEspressoHeightTrackerContexts(t *testing.T) {
	testEspressoWorkerContexts(t, func(t *testing.T, s *espressoTransactionSubmitter) {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.trackBlockHeight() }()
	})
}

// espressoServiceTestSetup supplies valid signing and configuration for client
// initialization without an L1 connection or enclave.
func espressoServiceTestSetup(t *testing.T, queryURL string) (*BatcherService, *CLIConfig) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	manager := new(txmgrmocks.TxManager)
	manager.On("From").Return(crypto.PubkeyToAddress(key.PublicKey))
	manager.On("ChainID").Return(eth.ChainIDFromUInt64(1))

	service := &BatcherService{Log: testlog.Logger(t, log.LevelDebug), TxManager: manager}
	cfg := &CLIConfig{
		L1EthRpc: "http://unused.invalid",
		TxMgrConfig: txmgr.CLIConfig{
			PrivateKey:     hex.EncodeToString(crypto.FromECDSA(key)),
			NetworkTimeout: 10 * time.Millisecond,
		},
		Espresso: espresso.CLIConfig{
			Enabled:                    true,
			QueryServiceURL:            queryURL,
			L1URL:                      "http://unused.invalid",
			LightClientAddr:            common.Address{1},
			EspressoAttestationService: "http://unused.invalid",
			PollInterval:               time.Second,
			VerifyReceiptMaxBlocks:     10,
			VerifyReceiptSafetyTimeout: time.Minute,
			VerifyReceiptRetryDelay:    time.Second,
			TestingBatcherPrivateKey:   key,
		},
	}
	return service, cfg
}

// observedEspressoSubmissionClient reports real SDK results without changing retries.
type observedEspressoSubmissionClient struct {
	espressoSubmissionClient
	results chan error
}

func (c *observedEspressoSubmissionClient) SubmitTransaction(ctx context.Context, tx espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error) {
	hash, err := c.espressoSubmissionClient.SubmitTransaction(ctx, tx)
	select {
	case c.results <- err:
	default:
	}
	return hash, err
}

func TestInitEspressoSubmissionTimeoutAndRecovery(t *testing.T) {
	expectedHash, err := taggedbase64.New("TX", []byte("second job"))
	require.NoError(t, err)
	serverRecovered := make(chan struct{})
	requestReceived := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requestReceived <- struct{}{}:
		default:
		}
		select {
		case <-serverRecovered:
			if err := json.NewEncoder(w).Encode(expectedHash); err != nil {
				t.Error(err)
			}
			return
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	t.Cleanup(server.Close)
	service, cfg := espressoServiceTestSetup(t, server.URL)
	cfg.TxMgrConfig.NetworkTimeout = 100 * time.Millisecond
	require.NoError(t, service.initEspresso(t.Context(), cfg))
	setup := &DriverSetup{}
	service.applyEspressoDriverSetup(setup)
	client := &observedEspressoSubmissionClient{
		espressoSubmissionClient: setup.Espresso.Client,
		results:                  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(t.Context())
	submitter := NewEspressoTransactionSubmitter(WithContext(ctx),
		WithEspressoSubmissionClient(client), WithEspressoNetworkTimeout(cfg.TxMgrConfig.NetworkTimeout))
	t.Cleanup(func() { cancel(); submitter.wg.Wait() })

	type submissionResult struct {
		hash *espressoCommon.TaggedBase64
		ok   bool
	}
	result := make(chan submissionResult, 1)
	submitter.wg.Add(1)
	go func() {
		defer submitter.wg.Done()
		hash, ok := submitter.submitToEspresso(ctx, &espressoCommon.Transaction{})
		result <- submissionResult{hash: hash, ok: ok}
	}()
	receiveTestValue(t, requestReceived)
	submitErr := receiveTestValue(t, client.results)
	require.ErrorIs(t, submitErr, sdkclient.ErrEphemeral)
	require.ErrorContains(t, submitErr, context.DeadlineExceeded.Error())
	require.NoError(t, ctx.Err(), "request timeout must not cancel the parent context")

	// The same transaction must retry and succeed after the endpoint recovers.
	close(serverRecovered)
	response := receiveTestValue(t, result)
	require.True(t, response.ok)
	require.Equal(t, expectedHash, response.hash)
}

func TestInitEspressoSingleEndpointReads(t *testing.T) {
	hash, err := taggedbase64.New("TX", []byte("test transaction"))
	require.NoError(t, err)
	responses := map[string]any{
		"/status/block-height":                            uint64(42),
		"/availability/transaction/hash/" + hash.String(): espressoCommon.TransactionQueryData{Hash: hash, BlockHeight: 42},
		"/availability/header/1/2":                        []espressoCommon.HeaderImpl{},
		"/availability/limits":                            espressoCommon.LimitsData{LargeObjectRangeLimit: 10},
		"/availability/block/1/2/namespace/7":             []espressoCommon.NamespaceTransactionsRangeData{{}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	service, cfg := espressoServiceTestSetup(t, server.URL)
	require.NoError(t, service.initEspresso(t.Context(), cfg))
	setup := &DriverSetup{}
	service.applyEspressoDriverSetup(setup)
	client := setup.Espresso.Client
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	t.Run("height", func(t *testing.T) {
		height, err := client.FetchLatestBlockHeight(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(42), height)
	})
	t.Run("inclusion verification", func(t *testing.T) {
		tx, err := client.FetchTransactionByHash(ctx, hash)
		require.NoError(t, err)
		require.Equal(t, hash, tx.Hash)
		require.Equal(t, uint64(42), tx.BlockHeight)
	})
	t.Run("streamer headers", func(t *testing.T) {
		headers, err := client.FetchHeadersByRange(ctx, 1, 2)
		require.NoError(t, err)
		require.Empty(t, headers)
	})
	t.Run("streamer namespace transactions", func(t *testing.T) {
		blocks, err := client.FetchNamespaceTransactionsInRange(ctx, 1, 2, 7)
		require.NoError(t, err)
		require.Len(t, blocks, 1)
	})
}

func TestInitEspressoDisabledClientIsNil(t *testing.T) {
	service := &BatcherService{}
	require.NoError(t, service.initEspresso(t.Context(), &CLIConfig{}))
	manager := new(txmgrmocks.TxManager)
	manager.On("From").Return(common.Address{})
	service.TxManager = manager

	setup := &DriverSetup{}
	service.applyEspressoDriverSetup(setup)
	require.Nil(t, setup.Espresso.Client)
}

// stalledChainSigner records the request context and waits for cancellation.
type stalledChainSigner struct {
	opcrypto.ChainSigner
	calls chan context.Context
}

func (s *stalledChainSigner) Sign(ctx context.Context, _ []byte) ([]byte, error) {
	s.calls <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

// derivationCheckL1Client serves L1 headers to the derivation check.
type derivationCheckL1Client struct {
	L1Client
	l1HeaderFetcher
}

func (c *derivationCheckL1Client) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return c.l1HeaderFetcher.HeaderByNumber(ctx, number)
}

// Signing must receive a bounded context after the block passes derivation checks.
func TestQueueBlockToEspressoSigningContext(t *testing.T) {
	testEspressoCallContexts(t, func(t *testing.T, ctx context.Context, timeout time.Duration, calls chan context.Context) func(error) {
		batcher, _ := setup(t, nil)
		batcher.Config.NetworkTimeout = timeout
		batcher.Espresso.ChainSigner = &stalledChainSigner{calls: calls}
		// The block must pass the derivation check for signing to be reached.
		batcher.RollupConfig = &rollup.Config{
			Genesis:           batcher.RollupConfig.Genesis,
			L2ChainID:         batcher.RollupConfig.L2ChainID,
			BlockTime:         2,
			SeqWindowSize:     10,
			MaxSequencerDrift: 600,
		}
		const l1Number, l1Time = 100, 1000
		l1Header := types.NewBlock(&types.Header{
			BaseFee:    big.NewInt(10),
			Difficulty: common.Big0,
			Number:     big.NewInt(l1Number),
			Time:       l1Time,
		}, nil, nil, trie.NewStackTrie(nil), types.DefaultBlockConfig).Header()
		l1 := &fakeL1{headers: make([]*types.Header, l1Number+1)}
		l1.headers[l1Number] = l1Header
		batcher.L1Client = &derivationCheckL1Client{l1HeaderFetcher: l1}
		parent := eth.L2BlockRef{
			Hash:     common.Hash{0xaa},
			Number:   1,
			Time:     l1Time,
			L1Origin: eth.HeaderBlockID(l1Header),
		}
		block := newMiniL2BlockWithChainIDNumberParentAndL1Information(0, batcher.RollupConfig.L2ChainID,
			big.NewInt(int64(parent.Number+1)), parent.Hash, l1Number, l1Time)
		header := block.Header()
		header.Time = parent.Time + batcher.RollupConfig.BlockTime
		block = block.WithSeal(header)
		result := make(chan error, 1)
		go func() { result <- batcher.queueBlockToEspresso(ctx, parent, block) }()
		return func(expectedErr error) {
			require.ErrorIs(t, receiveTestValue(t, result), expectedErr)
		}
	})
}
