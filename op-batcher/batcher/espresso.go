package batcher

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	espressoClient "github.com/EspressoSystems/espresso-network/sdks/go/client"
	tagged_base64 "github.com/EspressoSystems/espresso-network/sdks/go/tagged-base64"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"github.com/ethereum-optimism/optimism/espresso"
	"github.com/ethereum-optimism/optimism/op-batcher/metrics"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/bigs"
	"github.com/ethereum-optimism/optimism/op-service/clock"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/retry"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
)

// EspressoOnchainProof is the proof structure returned by the attestation service for onchain verification.
type EspressoOnchainProof struct {
	Proof    json.RawMessage `json:"proof,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	RawProof struct {
		Journal string `json:"journal"`
	} `json:"raw_proof"`
	OnchainProof string `json:"onchain_proof"`
}

// Preserve the four-call limit of each original worker pool. Transaction
// admission remains separate so catch-up can keep 128 transactions in flight.
const espressoWorkerConcurrency = 4

// espressoTransactionSubmitter submits transactions to Espresso and confirms
// their receipts. Each accepted transaction runs its whole lifecycle (submit,
// then poll for the receipt) in its own goroutine, bounded by an errgroup so at
// most maxInFlight run at once.
type espressoTransactionSubmitter struct {
	ctx                        context.Context
	logger                     log.Logger
	metr                       metrics.Metricer
	wg                         *sync.WaitGroup
	eg                         *errgroup.Group // bounds concurrent submitAndConfirm goroutines
	espresso                   espressoSubmissionClient
	networkTimeout             time.Duration
	latestBlockHeight          atomic.Uint64 // shared HotShot block height, updated by trackBlockHeight
	verifyReceiptMaxBlocks     uint64
	verifyReceiptSafetyTimeout time.Duration
	verifyReceiptRetryDelay    time.Duration
	maxInFlight                int
	clock                      clock.Clock
	submitSlots                chan struct{}
	verifySlots                chan struct{}
	receiptRetries             *rate.Limiter
}

// espressoSubmissionClient provides the client methods used by submission and receipt workers.
type espressoSubmissionClient interface {
	SubmitTransaction(ctx context.Context, tx espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error)
	FetchTransactionByHash(ctx context.Context, hash *espressoCommon.TaggedBase64) (espressoCommon.TransactionQueryData, error)
	FetchLatestBlockHeight(ctx context.Context) (uint64, error)
}

// EspressoTransactionSubmitterConfig is a configuration struct for the
// EspressoTransactionSubmitter. It contains the configurable details for
// creating the EspressoTransactionSubmitter.
type EspressoTransactionSubmitterConfig struct {
	Ctx                        context.Context
	Logger                     log.Logger
	Metrics                    metrics.Metricer
	EspressoSubmissionClient   espressoSubmissionClient
	NetworkTimeout             time.Duration
	Wg                         *sync.WaitGroup
	VerifyReceiptMaxBlocks     uint64
	VerifyReceiptSafetyTimeout time.Duration
	VerifyReceiptRetryDelay    time.Duration
	MaxInFlightJobs            int
	Clock                      clock.Clock
}

// EspressoTransactionSubmitterOption is a function that can be used to
// configure the EspressoTransactionSubmitterConfig.
type EspressoTransactionSubmitterOption func(*EspressoTransactionSubmitterConfig)

// WithContext is an option that can be used to set the Espresso client
// for the EspressoTransactionSubmitterConfig.
func WithContext(ctx context.Context) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.Ctx = ctx
	}
}

// WithEspressoLogger sets the logger for transaction submission and verification.
// If unset or nil, the submitter uses the root logger for compatibility.
func WithEspressoLogger(logger log.Logger) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.Logger = logger
	}
}

// WithEspressoMetrics sets the metrics recorder for active transaction lifecycles.
// If unset or nil, metrics recording is disabled.
func WithEspressoMetrics(metr metrics.Metricer) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.Metrics = metr
	}
}

// WithEspressoSubmissionClient sets the submission and receipt client for
// EspressoTransactionSubmitterConfig.
func WithEspressoSubmissionClient(client espressoSubmissionClient) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.EspressoSubmissionClient = client
	}
}

// WithEspressoNetworkTimeout sets the deadline budget for each submission,
// receipt lookup, and block-height query.
func WithEspressoNetworkTimeout(timeout time.Duration) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.NetworkTimeout = timeout
	}
}

// WithWaitGroup is an option that can be used to set the wait group
// for the EspressoTransactionSubmitterConfig.
func WithWaitGroup(wg *sync.WaitGroup) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.Wg = wg
	}
}

// WithVerifyReceiptMaxBlocks sets the number of HotShot blocks to wait for a
// submitted transaction to become queryable before re-submitting.
func WithVerifyReceiptMaxBlocks(n uint64) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.VerifyReceiptMaxBlocks = n
	}
}

// WithVerifyReceiptSafetyTimeout sets the wall-clock backstop for receipt
// verification. If the block height tracker is stale or broken, re-submission
// is triggered after this duration.
func WithVerifyReceiptSafetyTimeout(d time.Duration) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.VerifyReceiptSafetyTimeout = d
	}
}

// WithVerifyReceiptRetryDelay sets the delay between receipt verification retries.
func WithVerifyReceiptRetryDelay(d time.Duration) EspressoTransactionSubmitterOption {
	return func(config *EspressoTransactionSubmitterConfig) {
		config.VerifyReceiptRetryDelay = d
	}
}

// NewEspressoTransactionSubmitter creates a new EspressoTransactionSubmitter
// throttle with the given context and espresso client.  It will create a new
// transaction submitter with some default options, and apply those options to
// the configuration.
//
// The resulting instance should reflect the given configuration.
// After returning, the caller should call Start to launch the block-height
// tracker, after which transactions can be submitted via SubmitTransaction.
func NewEspressoTransactionSubmitter(options ...EspressoTransactionSubmitterOption) *espressoTransactionSubmitter {
	config := EspressoTransactionSubmitterConfig{
		Ctx:                        context.Background(),
		NetworkTimeout:             10 * time.Second,
		Wg:                         new(sync.WaitGroup),
		VerifyReceiptMaxBlocks:     espresso.DefaultVerifyReceiptMaxBlocks,
		VerifyReceiptSafetyTimeout: espresso.DefaultVerifyReceiptSafetyTimeout,
		VerifyReceiptRetryDelay:    espresso.DefaultVerifyReceiptRetryDelay,
		MaxInFlightJobs:            espresso.DefaultMaxInFlightRequestsToEspresso,
		Clock:                      clock.SystemClock,
	}

	for _, option := range options {
		option(&config)
	}

	if config.EspressoSubmissionClient == nil {
		panic("Espresso submission client is required")
	}

	if config.MaxInFlightJobs < 1 {
		panic("Espresso transaction limit must be positive")
	}
	if config.Clock == nil || config.VerifyReceiptRetryDelay <= 0 {
		panic("Espresso clock and positive receipt retry delay are required")
	}

	if config.Logger == nil {
		config.Logger = log.Root()
	}
	if config.Metrics == nil {
		config.Metrics = metrics.NoopMetrics
	}

	eg := new(errgroup.Group)
	eg.SetLimit(config.MaxInFlightJobs)

	return &espressoTransactionSubmitter{
		ctx:                        config.Ctx,
		logger:                     config.Logger,
		metr:                       config.Metrics,
		wg:                         config.Wg,
		eg:                         eg,
		espresso:                   config.EspressoSubmissionClient,
		networkTimeout:             config.NetworkTimeout,
		verifyReceiptMaxBlocks:     config.VerifyReceiptMaxBlocks,
		verifyReceiptSafetyTimeout: config.VerifyReceiptSafetyTimeout,
		verifyReceiptRetryDelay:    config.VerifyReceiptRetryDelay,
		maxInFlight:                config.MaxInFlightJobs,
		clock:                      config.Clock,
		submitSlots:                make(chan struct{}, espressoWorkerConcurrency),
		verifySlots:                make(chan struct{}, espressoWorkerConcurrency),
		receiptRetries:             rate.NewLimiter(rate.Limit(float64(espressoWorkerConcurrency)/config.VerifyReceiptRetryDelay.Seconds()), espressoWorkerConcurrency),
	}
}

// ErrTooManyInFlightRequests is returned when the maximum number of in-flight
// transactions is already running, so a new one cannot be started right now.
type ErrTooManyInFlightRequests struct {
	MaxInFlightRequests int
}

// Error implements error
func (e ErrTooManyInFlightRequests) Error() string {
	return fmt.Sprintf("too many requests in flight to espresso, maximum allowed: %d", e.MaxInFlightRequests)
}

// SubmitTransaction starts a goroutine that submits the transaction to Espresso
// and confirms its receipt, retrying as needed.
//
// It does NOT block: if the maximum number of in-flight transactions is already
// running, it returns ErrTooManyInFlightRequests immediately so the caller can
// apply back pressure and try again later.
func (s *espressoTransactionSubmitter) SubmitTransaction(tx *espressoCommon.Transaction) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	// wg tracks the goroutine for shutdown; the errgroup bounds concurrency.
	s.wg.Add(1)
	started := s.eg.TryGo(func() error {
		defer s.wg.Done()
		s.metr.RecordEspressoTransactionStarted()
		defer s.metr.RecordEspressoTransactionFinished()
		s.submitAndConfirm(s.ctx, tx)
		return nil
	})
	if !started {
		s.wg.Done()
		return ErrTooManyInFlightRequests{MaxInFlightRequests: s.maxInFlight}
	}
	return nil
}

// Evaluation result for a job.
type JobEvaluation int

const (
	// Continue handling the current job.
	Handle JobEvaluation = iota
	// Retry the submission.
	RetrySubmission
	// Retry the verification.
	RetryVerification
	// Stop processing a transaction after a permanent error.
	Skip
)

// Evaluate the submission job.
//
// # Returns
//
// * If there is no error: Handle.
//
// * If the error is permanent: Skip.
//
// * Otherwise: RetrySubmission.
func evaluateSubmission(err error) JobEvaluation {
	// If there's no error, continue handling the submission.
	if err == nil {
		return Handle
	}

	if errors.Is(err, espressoClient.ErrPermanent) {
		return Skip
	}

	// Otherwise, retry the submission.
	return RetrySubmission
}

// submitAndConfirm runs the full lifecycle for one transaction: submit it to
// Espresso, then poll until its receipt is verifiable. A verification timeout
// loops back to re-submit. It returns once the transaction is confirmed,
// permanently fails, or the session context is cancelled.
func (s *espressoTransactionSubmitter) submitAndConfirm(ctx context.Context, tx *espressoCommon.Transaction) {
	allowImmediateLookup := true
	for {
		hash, ok := s.submitToEspresso(ctx, tx)
		if !ok {
			return // session cancelled or submission permanently failed
		}

		outcome := s.confirmReceipt(ctx, hash, allowImmediateLookup)
		allowImmediateLookup = false
		switch outcome {
		case verifyDone:
			s.logger.Info("Transaction confirmed on Espresso", "hash", hash.String())
			return
		case verifyResubmit:
			continue // verification timed out; submit a fresh copy
		default: // verifyAbort
			return
		}
	}
}

// submitToEspresso retries transient and unclassified errors with exponential
// backoff. Permanent errors end this transaction, preserving the existing policy.
func (s *espressoTransactionSubmitter) submitToEspresso(ctx context.Context, tx *espressoCommon.Transaction) (*espressoCommon.TaggedBase64, bool) {
	backoff := retry.Exponential()
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return nil, false
		}
		hash, err := s.submitAttempt(ctx, tx)
		if ctx.Err() != nil {
			return nil, false
		}
		s.logEspressoRequestError("submit", err)
		switch evaluateSubmission(err) {
		case Handle:
			s.logger.Info("Submitted transaction to Espresso", "hash", hash)
			return hash, true
		case Skip:
			return nil, false
		}
		if s.clock.SleepCtx(ctx, backoff.Duration(attempt)) != nil {
			return nil, false
		}
	}
}

func (s *espressoTransactionSubmitter) submitAttempt(ctx context.Context, tx *espressoCommon.Transaction) (*espressoCommon.TaggedBase64, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case s.submitSlots <- struct{}{}:
	}
	defer func() { <-s.submitSlots }()
	callCtx, cancel := context.WithTimeout(ctx, s.networkTimeout)
	defer cancel()
	return s.espresso.SubmitTransaction(callCtx, *tx)
}

// Keep diagnostics at the call sites so the evaluation functions stay pure.
func (s *espressoTransactionSubmitter) logEspressoRequestError(stage string, err error) {
	if errors.Is(err, espressoClient.ErrPermanent) {
		s.logger.Error("Espresso request failed permanently", "stage", stage, "err", err)
	} else if err != nil && !errors.Is(err, espressoClient.ErrEphemeral) {
		s.logger.Warn("Espresso error not explicitly marked as retryable or not", "stage", stage, "err", err)
	}
}

// verifyOutcome is the result of confirmReceipt.
type verifyOutcome int

const (
	verifyDone     verifyOutcome = iota // receipt is verifiable; we are done
	verifyResubmit                      // verification timed out; re-submit
	verifyAbort                         // permanent error or session context cancelled
)

// confirmReceipt gives each submission round fresh verification windows. Only
// the first lookup of a newly admitted transaction bypasses the retry budget.
// Subsequent lookups preserve the original worker pool's aggregate retry rate:
// four calls per configured retry interval, with at most four RPCs in progress.
func (s *espressoTransactionSubmitter) confirmReceipt(ctx context.Context, hash *espressoCommon.TaggedBase64, allowImmediateLookup bool) verifyOutcome {
	startTime := s.clock.Now()
	var startHeight uint64
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return verifyAbort
		}
		if attempt > 0 {
			if s.clock.SleepCtx(ctx, s.verifyReceiptRetryDelay) != nil {
				return verifyAbort
			}
		}
		// Retries and resubmissions share the budget; a new transaction may
		// perform its first lookup immediately.
		needsRetryBudget := attempt > 0 || !allowImmediateLookup
		if needsRetryBudget && !s.waitReceiptRetry(ctx) {
			return verifyAbort
		}
		select {
		case <-ctx.Done():
			return verifyAbort
		case s.verifySlots <- struct{}{}:
		}
		if attempt == 0 {
			// Queue waiting counts toward the safety deadline, but the height
			// window starts when the first lookup acquires RPC capacity.
			startHeight = s.latestBlockHeight.Load()
		}
		callCtx, cancel := context.WithTimeout(ctx, s.networkTimeout)
		_, err := s.espresso.FetchTransactionByHash(callCtx, hash)
		cancel()
		<-s.verifySlots
		if ctx.Err() != nil {
			return verifyAbort
		}
		s.logEspressoRequestError("verify", err)
		currentHeight := s.latestBlockHeight.Load()
		if startHeight == 0 && currentHeight > 0 {
			startHeight = currentHeight
		}
		switch s.evaluateVerification(err, startHeight, currentHeight, startTime, s.clock.Now()) {
		case Handle:
			return verifyDone
		case Skip:
			return verifyAbort
		case RetrySubmission:
			s.logger.Info("Espresso verification window expired; re-submitting", "hash", hash,
				"startHeight", startHeight, "currentHeight", currentHeight)
			return verifyResubmit
		}
	}
}

func (s *espressoTransactionSubmitter) waitReceiptRetry(ctx context.Context) bool {
	reservation := s.receiptRetries.ReserveN(s.clock.Now(), 1)
	delay := reservation.DelayFrom(s.clock.Now())
	if delay <= 0 {
		return ctx.Err() == nil
	}
	if s.clock.SleepCtx(ctx, delay) != nil {
		reservation.CancelAt(s.clock.Now())
		return false
	}
	return true
}

// Default values for receipt verification tuning are defined as exported
// constants in the espresso package (espresso.DefaultVerifyReceipt*) so that
// the CLI flag defaults and this batcher logic share a single source of truth.

// evaluateVerification evaluates the verification job response.
//
// # Returns
//
// * If there is no error: Handle.
//
// * If the error is permanent: Skip.
//
// * If enough HotShot blocks have passed since verification started: RetrySubmission.
//
// * If the wall-clock safety timeout is exceeded: RetrySubmission.
//
// * Otherwise: RetryVerification.
func (s *espressoTransactionSubmitter) evaluateVerification(err error, startHeight, currentHeight uint64, startTime, now time.Time) JobEvaluation {
	// If there's no error, continue handling the verification.
	if err == nil {
		return Handle
	}

	if errors.Is(err, espressoClient.ErrPermanent) {
		return Skip
	}

	// Use subtraction after checking ordering to avoid overflowing startHeight.
	if startHeight > 0 && currentHeight >= startHeight && currentHeight-startHeight >= s.verifyReceiptMaxBlocks {
		return RetrySubmission
	}
	if now.Sub(startTime) > s.verifyReceiptSafetyTimeout {
		return RetrySubmission
	}

	// Otherwise, retry the verification.
	return RetryVerification
}

// trackBlockHeight shares the latest height across receipt verification jobs.
func (s *espressoTransactionSubmitter) trackBlockHeight() {
	for {
		if s.ctx.Err() != nil {
			return
		}
		callCtx, cancel := context.WithTimeout(s.ctx, s.networkTimeout)
		height, err := s.espresso.FetchLatestBlockHeight(callCtx)
		cancel()
		if err == nil {
			s.latestBlockHeight.Store(height)
		} else if s.ctx.Err() == nil {
			s.logger.Debug("failed to fetch latest block height for verification tracking", "err", err)
		}
		timer := s.clock.NewTimer(s.verifyReceiptRetryDelay)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.Ch():
			timer.Stop()
		}
	}
}

// Start registers the tracker before launching it. In production the queueing
// loop also owns a slot in this wait group, so shutdown waits for that producer
// before the group can drain and no later TryGo can race the final Wait.
func (s *espressoTransactionSubmitter) Start() {
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.trackBlockHeight() }()
}

// queueBlockToEspresso converts a block to an EspressoBatch, checks it against the
// derivation batch rules on top of parent, then signs and queues it for submission.
// On error, the block loader leaves the block unqueued so it can retry.
func (l *BatchSubmitter) queueBlockToEspresso(ctx context.Context, parent eth.L2BlockRef, block *types.Block) error {
	espressoBatch, err := derivation.BlockToEspressoBatch(l.RollupConfig, block)
	if err != nil {
		l.Log.Warn("Failed to derive batch from block", "err", err)
		return fmt.Errorf("failed to derive batch from block: %w", err)
	}

	if err := checkDerivationRules(ctx, l.RollupConfig, l.Log.New("block", eth.ToBlockID(block)), l.L1Client,
		l.Config.NetworkTimeout, parent, &espressoBatch.Batch); err != nil {
		var rejected *ErrBatchRejected
		if errors.As(err, &rejected) {
			// The block will be refetched and rejected on every tick until the
			// sequencer reorgs it away, so throttle the log.
			l.degradedLog.Warn(l.Log, "invalidBatch", "Refusing to sign block that violates derivation rules",
				"block", eth.ToBlockID(block), "parent", parent.ID(), "err", err)
		}
		return fmt.Errorf("derivation check failed: %w", err)
	}
	l.degradedLog.Clear(l.Log, "invalidBatch", "Derivation check passing again")

	signCtx, cancel := context.WithTimeout(ctx, l.Config.NetworkTimeout)
	transaction, err := espressoBatch.ToEspressoTransaction(signCtx, bigs.Uint64Strict(l.RollupConfig.L2ChainID), l.Espresso.ChainSigner)
	cancel()
	if err != nil {
		l.Log.Warn("Failed to create Espresso transaction from a batch", "err", err)
		return fmt.Errorf("failed to create Espresso transaction from a batch: %w", err)
	}

	commitment := transaction.Commit()
	hash, _ := tagged_base64.New("TX", commitment[:])
	l.Log.Info("Created Espresso transaction from batch", "hash", hash, "batchNr", bigs.Uint64Strict(espressoBatch.BatchHeader.Number))

	if err := l.espressoSession.submitter.SubmitTransaction(transaction); err != nil {
		return fmt.Errorf("failed to submit job to espresso: %w", err)
	}

	return nil
}

// espressoSyncChannelManager reconciles the channel manager with the latest sync
// status, reporting whether to skip draining because the snapshot is stale or
// the sequencer is out of sync (malformed status or reversed CurrentL1). The
// streamer refreshes L1 finality and fetches HotShot blocks from its own poll loops.
func (l *BatchSubmitter) espressoSyncChannelManager(newSyncStatus *eth.SyncStatus, epoch uint64) (skipDrain bool) {
	// Lock order: streamer before channelMgr so the clear + re-anchor below stay atomic
	// without deadlocking.
	l.espressoStreamerMutex.Lock()
	defer l.espressoStreamerMutex.Unlock()
	if l.espressoClearEpoch != epoch {
		l.Log.Info("State cleared before syncing the channel manager, refreshing sync status next tick")
		return true
	}
	l.channelMgrMutex.Lock()
	defer l.channelMgrMutex.Unlock()
	syncActions, outOfSync := computeSyncActions(*newSyncStatus, l.prevCurrentL1, l.channelMgr.blocks, l.channelMgr.channelQueue, l.Log)
	if outOfSync {
		l.degradedLog.Warn(l.Log, "sequencerOutOfSync", "Sequencer is out of sync, retrying next tick.")
		return true
	}
	l.degradedLog.Clear(l.Log, "sequencerOutOfSync", "Sequencer back in sync")
	l.prevCurrentL1 = newSyncStatus.CurrentL1
	if syncActions.clearState != nil {
		l.channelMgr.Clear(*syncActions.clearState)
	} else {
		l.channelMgr.PruneSafeBlocks(syncActions.blocksToPrune)
		l.channelMgr.PruneChannels(syncActions.channelsToPrune)
	}
	if l.channelMgr.blocks.Len() == 0 {
		// Finality may prune the streamer's current slot without moving its
		// cursor. With no unsafe blocks buffered, resume from the canonical head.
		if l.channelMgr.tip != (common.Hash{}) && l.channelMgr.tip != newSyncStatus.LocalSafeL2.Hash {
			l.channelMgr.Clear(newSyncStatus.LocalSafeL2.L1Origin)
		}
		l.espressoSession.streamer.SetBatchPosition(newSyncStatus.LocalSafeL2)
	}
	return false
}

type espressoLoadResult uint8

const (
	espressoLoadStop espressoLoadResult = iota
	espressoLoadAdded
	espressoLoadReset
)

// espressoLoadBatch handles one batch atomically with respect to resets. A reset
// result asks the caller to clear state after this function releases the lock.
func (l *BatchSubmitter) espressoLoadBatch(ctx context.Context, status *eth.SyncStatus, epoch uint64) espressoLoadResult {
	// Hold the lock across Peek -> AddL2Block -> AdvancePosition so clearState
	// cannot desync the streamer position from the channel manager mid-batch.
	l.espressoStreamerMutex.Lock()
	defer l.espressoStreamerMutex.Unlock()

	if l.espressoClearEpoch != epoch {
		l.Log.Info("State cleared during the drain, refreshing sync status next tick")
		return espressoLoadStop
	}

	// Peek may read the batcher address from L1 for an undecided batch. Bound
	// it so a stalled endpoint cannot hold the lock indefinitely. On timeout,
	// the batch stays undecided and the next tick retries.
	peekCtx, cancel := context.WithTimeout(ctx, l.Config.NetworkTimeout)
	batch := l.espressoSession.streamer.Peek(peekCtx)
	cancel()
	// Peek may return a cached batch even after the loading context is canceled.
	if ctx.Err() != nil || batch == nil {
		return espressoLoadStop
	}

	// A batch at or below the local-safe head is already derived from L1.
	// Jump past the whole stale range using the canonical sync-status ref,
	// rather than promoting a stale candidate's hash to the streamer's tip.
	if batch.Number() <= status.LocalSafeL2.Number {
		l.Log.Info("Peeked batch at or below the local-safe head, re-anchoring the streamer",
			"batchNr", batch.Number(), "localSafeL2", status.LocalSafeL2)
		l.espressoSession.streamer.SetBatchPosition(status.LocalSafeL2)
		return espressoLoadStop
	}

	// ToBlock must not fail transiently. Advancing past a malformed batch
	// would promote a block the channel manager never received to the tip,
	// stalling later batches, so reset instead of skipping it.
	block, err := batch.ToBlock(l.RollupConfig)
	if err != nil {
		l.Log.Error("failed to convert singular batch to block", "err", err)
		return espressoLoadReset
	}

	l.Log.Info("Received block from Espresso",
		"blockNr", block.NumberU64(), "blockHash", block.Hash(), "parentHash", block.ParentHash())

	// Anyone holding the authorized batcher key can post to Espresso directly,
	// bypassing the check in queueBlockToEspresso, so re-check before the enclave
	// commits to the batch on L1.
	parent, err := l.espressoBatchParent(status)
	if err != nil {
		l.Log.Error("failed to get parent of streamed batch", "err", err)
		return espressoLoadReset
	}
	if block.ParentHash() != parent.Hash {
		l.Log.Warn("Streamed batch does not extend the channel manager tip, re-anchoring",
			"blockNr", block.NumberU64(), "parentHash", block.ParentHash(), "tip", parent.ID())
		return espressoLoadReset
	}
	if err := checkDerivationRules(ctx, l.RollupConfig, l.Log.New("block", eth.ToBlockID(block)), l.L1Client,
		l.Config.NetworkTimeout, parent, &batch.Batch); err != nil {
		var rejected *ErrBatchRejected
		if errors.As(err, &rejected) {
			l.degradedLog.Warn(l.Log, "invalidStreamedBatch", "Refusing to commit to streamed batch that violates derivation rules",
				"block", eth.ToBlockID(block), "parent", parent.ID(), "signer", batch.SignerAddress, "err", err)
		} else {
			// Undecided or a fetch error: retry on the next tick.
			l.degradedLog.Warn(l.Log, "streamedBatchCheckRetry", "Cannot check streamed batch yet, retrying",
				"block", eth.ToBlockID(block), "err", err)
		}
		return espressoLoadStop
	}
	l.degradedLog.Clear(l.Log, "invalidStreamedBatch", "Streamed batches passing the derivation check again")
	l.degradedLog.Clear(l.Log, "streamedBatchCheckRetry", "Streamed batch check recovered")


	payload, err := eth.BlockAsPayload(block, l.RollupConfig)
	if err != nil {
		l.Log.Error("failed to convert Espresso block to payload", "err", err)
		return espressoLoadReset
	}

	l.channelMgrMutex.Lock()
	err = l.channelMgr.AddL2Block(payload)
	l.channelMgrMutex.Unlock()
	if err != nil {
		l.Log.Error("failed to add L2 block to channel manager", "err", err)
		return espressoLoadReset
	}

	l.espressoSession.streamer.AdvancePosition()
	l.Log.Info("Added L2 block to channel manager", "blockNr", block.NumberU64())
	return espressoLoadAdded
}

// espressoBatchParent returns the block a streamed batch must build on: the last
// block in the channel manager, or the local-safe head if it holds none.
func (l *BatchSubmitter) espressoBatchParent(syncStatus *eth.SyncStatus) (eth.L2BlockRef, error) {
	l.channelMgrMutex.Lock()
	defer l.channelMgrMutex.Unlock()
	n := l.channelMgr.blocks.Len()
	if n == 0 {
		return syncStatus.LocalSafeL2, nil
	}
	last, _ := l.channelMgr.blocks.PeekN(n - 1)
	return derive.PayloadToBlockRef(l.RollupConfig, last.ExecutionPayload)
}

// Periodically refreshes the sync status and drains the Espresso streamer of any
// batches that extend the tip it is tracking.
// Owns publishSignal and unsafeBytesUpdated: it is their only closer, so the loops
// ranging over them (publishingLoop, throttlingLoop) terminate when this loop exits.
func (l *BatchSubmitter) espressoBatchLoadingLoop(ctx context.Context, wg *sync.WaitGroup, publishSignal chan pubInfo, unsafeBytesUpdated chan int64) {
	l.Log.Info("Starting EspressoBatchLoadingLoop", "polling interval", l.Config.Espresso.PollInterval)

	defer wg.Done()
	ticker := time.NewTicker(l.Config.Espresso.PollInterval)
	defer ticker.Stop()
	defer close(publishSignal)
	defer close(unsafeBytesUpdated)

	for {
		select {
		case <-ticker.C:
			// Read before the sync status: a clearState landing anywhere in this
			// tick makes the snapshot's LocalSafeL2 untrustworthy as the drain floor.
			l.espressoStreamerMutex.Lock()
			epoch := l.espressoClearEpoch
			l.espressoStreamerMutex.Unlock()

			newSyncStatus, err := l.getSyncStatus(ctx)
			if err != nil {
				l.degradedLog.Warn(l.Log, "syncStatusErr/espressoBatchLoading", "failed to refresh sync status", "err", err)
				continue
			}
			l.degradedLog.Clear(l.Log, "syncStatusErr/espressoBatchLoading", "sync status fetch recovered")

			// An out-of-sync status (zeroed fields or reversed CurrentL1) cannot
			// be trusted as the drain floor: with LocalSafeL2 zeroed, the
			// stale-batch re-anchor check never fires and already-derived blocks
			// would be republished. Skip loading, but keep signaling publication
			// of existing work as the base driver does while out of sync.
			if l.espressoSyncChannelManager(newSyncStatus, epoch) {
				l.tryPublishSignal(publishSignal, pubInfo{})
				continue
			}

			blocksAdded := 0

		drain:
			for {
				switch l.espressoLoadBatch(ctx, newSyncStatus, epoch) {
				case espressoLoadStop:
					break drain
				case espressoLoadReset:
					// The helper releases the streamer lock before clearState
					// acquires it again to clear and re-anchor.
					l.clearState(ctx)
					break drain
				case espressoLoadAdded:
					// During a large drain, signal periodically so throttling can
					// engage before the whole backlog is consumed.
					blocksAdded++
					if blocksAdded%100 == 0 {
						l.sendToThrottlingLoop(unsafeBytesUpdated)
					}
				}
			}
			l.sendToThrottlingLoop(unsafeBytesUpdated)
			l.tryPublishSignal(publishSignal, pubInfo{})

		case <-ctx.Done():
			l.Log.Info("espressoBatchLoadingLoop returning")
			return
		}
	}
}

type BlockLoader struct {
	queuedBlocks   []eth.L2BlockRef
	prevSyncStatus *eth.SyncStatus
	batcher        *BatchSubmitter
}

// reset drops the loader's queued-block state and clears the channel manager,
// re-anchoring the streamer to the safe head. It blocks until the clear succeeds
// or ctx is cancelled, pausing queueing and loading while reset RPCs retry.
func (l *BlockLoader) reset(ctx context.Context) {
	l.prevSyncStatus = nil
	l.queuedBlocks = nil
	l.batcher.clearState(ctx)
}

func (l *BlockLoader) EnqueueBlocks(ctx context.Context, blocksToQueue inclusiveBlockRange) {
	l.batcher.Log.Debug("Loading and queueing blocks", "range", blocksToQueue)
	for i := blocksToQueue.start; i <= blocksToQueue.end; i++ {
		block, err := l.batcher.fetchBlock(ctx, i)
		if err != nil {
			l.batcher.degradedLog.Warn(l.batcher.Log, "fetchBlockErr", "Failed to fetch block", "err", err)
			break
		}
		l.batcher.degradedLog.Clear(l.batcher.Log, "fetchBlockErr", "Block fetching recovered")

		for _, txn := range block.Transactions() {
			l.batcher.Log.Debug("tx hash before submitting to Espresso", "hash", txn.Hash().String())
		}

		if len(l.queuedBlocks) > 0 && block.ParentHash() != l.queuedBlocks[len(l.queuedBlocks)-1].Hash {
			l.batcher.Log.Warn("Found L2 reorg", "block_number", i)
			l.reset(ctx)
			break
		}

		blockRef, err := derive.L2BlockToBlockRef(l.batcher.RollupConfig, block)
		if err != nil {
			// NOTE: if we fail to convert an L2Block to a BlockRef, it's
			// unlikely that breaking here, and waiting for resubmission would
			// actually ever result in it succeeding.
			// For now, we add a log, but this may be a Fatal unrecoverable
			// error if it ever occurs.
			l.batcher.Log.Warn("failed to convert block to block reference", "err", err)
			break
		}

		parent, err := l.parentRef(ctx, block)
		if err != nil {
			l.batcher.Log.Warn("failed to get parent of block", "block_number", i, "err", err)
			break
		}

		err = l.batcher.queueBlockToEspresso(ctx, parent, block)
		if err != nil {
			l.batcher.Log.Debug("queue block to espresso failed", "err", err)
			break
		}

		l.queuedBlocks = append(l.queuedBlocks, blockRef)
	}
}

// parentRef returns the block the derivation check treats as the safe head
// when checking block: the last queued block, or, right after a start or
// reset, the parent fetched from the L2 RPC.
func (l *BlockLoader) parentRef(ctx context.Context, block *types.Block) (eth.L2BlockRef, error) {
	if len(l.queuedBlocks) > 0 {
		// EnqueueBlocks already checked that block builds on it.
		return l.queuedBlocks[len(l.queuedBlocks)-1], nil
	}
	if block.NumberU64() == 0 {
		return eth.L2BlockRef{}, errors.New("genesis block has no parent")
	}
	parent, err := l.batcher.fetchBlock(ctx, block.NumberU64()-1)
	if err != nil {
		return eth.L2BlockRef{}, err
	}
	if parent.Hash() != block.ParentHash() {
		return eth.L2BlockRef{}, fmt.Errorf("fetched parent %s does not match parent hash %s", parent.Hash(), block.ParentHash())
	}
	return derive.L2BlockToBlockRef(l.batcher.RollupConfig, parent)
}

type EnqueueBlockAction uint

const (
	ActionEnqueue = iota
	ActionRetry
	ActionReset
)

// This function is an analogue of `computeSyncActions` for Espresso batcher mode
//
// It computes the next block range to enqueue to Espresso based on new newSyncStatus and
// does a number of checks to ensure consistency of the chain.
//
// If reorg is detected, empty range and ActionReset is returned.
// If there isn't enough information or no blocks to load yet, empty range and ActionRetry is returned.
func (l *BlockLoader) nextBlockRange(newSyncStatus *eth.SyncStatus) (inclusiveBlockRange, EnqueueBlockAction) {
	// Mirror computeSyncActions' zero-field guard: op-node has transiently
	// reported statuses with individual fields zeroed while the rest are
	// populated (see sync_actions_test.go). Treating a zero LocalSafeL2 as the
	// queue floor would enqueue the entire pre-caffeination history, so retry
	// until the status is fully populated.
	if isZero(newSyncStatus.LocalSafeL2) ||
		isZero(newSyncStatus.UnsafeL2) ||
		isZero(newSyncStatus.HeadL1) ||
		isZero(newSyncStatus.CurrentL1) {
		l.batcher.degradedLog.Warn(l.batcher.Log, "emptySyncStatusField", "empty BlockRef in sync status",
			"localSafeL2", newSyncStatus.LocalSafeL2, "unsafeL2", newSyncStatus.UnsafeL2,
			"headL1", newSyncStatus.HeadL1, "currentL1", newSyncStatus.CurrentL1)
		return inclusiveBlockRange{}, ActionRetry
	}
	l.batcher.degradedLog.Clear(l.batcher.Log, "emptySyncStatusField", "sync status fully populated")

	if l.prevSyncStatus != nil && newSyncStatus.CurrentL1.Number < l.prevSyncStatus.CurrentL1.Number {
		// Sequencer restarted and hasn't caught up yet
		l.batcher.degradedLog.Warn(l.batcher.Log, "sequencerCurrentL1Reversed", "sequencer currentL1 reversed", "new currentL1", newSyncStatus.CurrentL1.Number, "previous currentL1", l.prevSyncStatus.CurrentL1.Number)
		return inclusiveBlockRange{}, ActionRetry
	}
	l.batcher.degradedLog.Clear(l.batcher.Log, "sequencerCurrentL1Reversed", "sequencer currentL1 caught up")

	l.prevSyncStatus = newSyncStatus

	// LocalSafeL2 rather than SafeL2 (cross-safe), for the same reason as
	// computeSyncActions: cross-safe can lag local-safe, and blocks at or below
	// local-safe are already derived from L1 so they must not be re-enqueued.
	// A populated LocalSafeL2 is always at or past the caffeination point
	// (startup gates on that; the guard above rejects zeroed statuses), so
	// pre-caffeination blocks - the fallback batcher's - are never enqueued.
	safeL2 := newSyncStatus.LocalSafeL2

	// State empty, just enqueue all unsafe blocks
	if len(l.queuedBlocks) == 0 {
		return inclusiveBlockRange{safeL2.Number + 1, newSyncStatus.UnsafeL2.Number}, ActionEnqueue
	}

	lastQueuedBlock := l.queuedBlocks[len(l.queuedBlocks)-1]
	firstQueuedBlock := l.queuedBlocks[0]
	nextSafeBlockNum := safeL2.Number + 1

	if lastQueuedBlock.Number >= newSyncStatus.UnsafeL2.Number {
		// nothing to enqueue, unsafe block number is not higher than safe
		return inclusiveBlockRange{}, ActionRetry
	}

	if lastQueuedBlock.Number < safeL2.Number {
		// derivation pipeline is somehow ahead of us, reset
		l.batcher.Log.Warn("safe head above newest queued block, resetting loader", "safeL2", safeL2, "lastQueuedBlock", lastQueuedBlock)
		return inclusiveBlockRange{}, ActionReset
	}

	if nextSafeBlockNum < firstQueuedBlock.Number {
		l.batcher.Log.Warn("next safe block is below oldest block in state")
		return inclusiveBlockRange{}, ActionReset
	}

	numBlocksToEnqueue := nextSafeBlockNum - firstQueuedBlock.Number

	if numBlocksToEnqueue > uint64(len(l.queuedBlocks)) {
		l.batcher.Log.Warn("safe head above newest block in state, resetting loader")
		return inclusiveBlockRange{}, ActionReset
	}

	if numBlocksToEnqueue > 0 && l.queuedBlocks[numBlocksToEnqueue-1].Hash != safeL2.Hash {
		l.batcher.Log.Warn("safe chain reorg, resetting loader")
		return inclusiveBlockRange{}, ActionReset
	}

	if safeL2.Number > firstQueuedBlock.Number {
		numFinalizedBlocksInQueue := safeL2.Number - firstQueuedBlock.Number
		l.batcher.Log.Warn(
			"Removing finalized blocks from queued",
			"numFinalizedBlocksInQueue", numFinalizedBlocksInQueue,
			"safeL2", safeL2,
			"firstQueuedBlock", firstQueuedBlock)
		l.queuedBlocks = l.queuedBlocks[numFinalizedBlocksInQueue:]
	}

	return inclusiveBlockRange{lastQueuedBlock.Number + 1, newSyncStatus.UnsafeL2.Number}, ActionEnqueue
}

// numBlocks is a convenience method for inclusiveBlockRange that can be
// utilized to quickly determine how many blocks are being referenced within
// the range.
func (i inclusiveBlockRange) numBlocks() uint64 {
	return 1 + i.end - i.start
}

// LARGE_BLOCK_GAP_THRESHOLD is a threshold for the number of blocks that we
// consider to be a "large gap" when queueing blocks to Espresso.  We're
// interested in being alerted when we're falling behind.
const LARGE_BLOCK_GAP_THRESHOLD = 30 * 60

// blockLoadingLoop
// -  polls the sequencer,
// -  queues unsafe blocks from the sequencer to Espresso
func (l *BatchSubmitter) espressoBatchQueueingLoop(ctx context.Context, wg *sync.WaitGroup) {
	ticker := time.NewTicker(l.Config.PollInterval)
	defer ticker.Stop()
	defer wg.Done()

	loader := BlockLoader{
		batcher: l,
	}

	// *
	// * BEFORE we start:
	// * - scan batchInbox from batchInbox.lastBackfilled
	// * - enqueue all batches from batchInbox that are _by fallback batcher_ to Espresso
	// * - wait for espresso queue to clear
	// * - set lastBackfilled to block height of the last of such batches
	// *

	for {
		select {
		case <-ticker.C:
			newSyncStatus, err := l.getSyncStatus(ctx)
			if err != nil {
				l.degradedLog.Warn(l.Log, "syncStatusErr/espressoBatchQueueing", "Couldn't get sync status", "error", err)
				continue
			}
			l.degradedLog.Clear(l.Log, "syncStatusErr/espressoBatchQueueing", "sync status fetch recovered")

			blocksToQueue, action := loader.nextBlockRange(newSyncStatus)

			// We add a check here to add visibility to us that we've exceeded
			// a threshold.
			if numBlocks := blocksToQueue.numBlocks(); numBlocks >= LARGE_BLOCK_GAP_THRESHOLD {
				l.Log.Warn("Large gap of blocks to enqueue to Espresso detected", "numBlocks", numBlocks, "blocksToQueue", blocksToQueue)
			}

			if action == ActionEnqueue {
				numEnqueuedBlocksBefore := len(loader.queuedBlocks)
				loader.EnqueueBlocks(ctx, blocksToQueue)
				numEnqueuedBlocksAfter := len(loader.queuedBlocks)

				// This is a check to help us determine whether we're able to
				// push through all of the blocks we've attempted to or not.
				if enqueued := numEnqueuedBlocksAfter - numEnqueuedBlocksBefore; enqueued < int(blocksToQueue.numBlocks()) {
					// We weren't able to submit all of the blocks to Espresso
					// that we were attempting to.
					//
					// TODO: We should probably throttle a bit.
					l.Log.Debug("Could not enqueue all blocks to Espresso", "enqueued", enqueued, "attempted", blocksToQueue.numBlocks())
				}
			} else if action == ActionReset {
				loader.reset(ctx)
			}

		case <-ctx.Done():
			l.Log.Info("blockLoadingLoop returning")
			return
		}
	}
}

func (l *BatchSubmitter) fetchBlock(ctx context.Context, blockNumber uint64) (*types.Block, error) {
	l2Client, err := l.EndpointProvider.PayloadSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting L2 client: %w", err)
	}

	cCtx, cancel := context.WithTimeout(ctx, l.Config.NetworkTimeout)
	defer cancel()

	envelope, err := l2Client.PayloadByNumber(cCtx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("getting L2 block: %w", err)
	}

	return envelopeToBlock(envelope)
}

// resolveTEEVerifierAddress queries the BatchAuthenticator contract to get the
// EspressoTEEVerifier address.
func (l *BatchSubmitter) resolveTEEVerifierAddress(ctx context.Context) (common.Address, error) {
	if l.batchAuth == nil {
		return common.Address{}, errors.New("no BatchAuthenticator configured")
	}
	addr, err := l.batchAuth.EspressoTEEVerifier(ctx)
	if err != nil {
		return common.Address{}, err
	}
	l.Log.Info("Resolved TEE verifier address", "address", addr.Hex())
	return addr, nil
}

func (l *BatchSubmitter) registerBatcher(ctx context.Context) error {
	if len(l.Espresso.Attestation) == 0 {
		l.Log.Warn("Attestation is empty, skipping registration")
		return nil
	}

	if l.Config.Espresso.AttestationService == "" {
		l.Log.Warn("EspressoAttestationServices is not set, skipping registration")
		return nil
	}

	if l.batchAuth == nil {
		return errors.New("no BatchAuthenticator configured")
	}
	l.Log.Info("Batch authenticator address", "value", l.batchAuth.addr)
	if err := l.batchAuth.ensureDeployed(ctx); err != nil {
		return err
	}

	onchainProof, err := l.GenerateZKProof(ctx, l.Espresso.Attestation)
	if err != nil {
		l.Log.Error("failed to generate zk proof from nitro attestation", "err", err)
		return fmt.Errorf("failed to generate zk proof from nitro attestation: %w", err)
	}

	journalBytes, err := hex.DecodeString(stripHexPrefix(onchainProof.RawProof.Journal))
	if err != nil {
		l.Log.Error("failed to decode journal hex string", "err", err)
		return fmt.Errorf("failed to decode journal hex string: %w", err)
	}
	onchainProofBytes, err := hex.DecodeString(stripHexPrefix(onchainProof.OnchainProof))
	if err != nil {
		l.Log.Error("failed to decode onchain proof hex string", "err", err)
		return fmt.Errorf("failed to decode onchain proof hex string: %w", err)
	}
	log.Info("successfully generated zk proof from nitro attestation")

	candidate, err := l.batchAuth.RegisterSignerTx(journalBytes, onchainProofBytes)
	if err != nil {
		return fmt.Errorf("failed to create registerSigner transaction: %w", err)
	}

	l.Log.Info("Registering batcher with the BatchAuthenticator contract")
	_, err = l.Txmgr.Send(ctx, candidate)
	if err != nil {
		return fmt.Errorf("failed to send registerBatcher transaction: %w", err)
	}

	l.Log.Info("Registered batcher with the BatchAuthenticator contract")

	return nil
}

func (l *BatchSubmitter) GenerateZKProof(ctx context.Context, attestationBytes []byte) (*EspressoOnchainProof, error) {
	attestationServiceURL := strings.TrimSuffix(l.Config.Espresso.AttestationService, "/")
	url := attestationServiceURL + "/generate_proof"
	request, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(attestationBytes))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "application/octet-stream")
	client := http.Client{
		Timeout: 5 * time.Minute,
	}
	res, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer (func() {
		_ = res.Body.Close()
	})()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("received non-200 response: %d", res.StatusCode)
	}

	responseData, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	var zkProof EspressoOnchainProof
	err = json.Unmarshal(responseData, &zkProof)
	if err != nil {
		return nil, err
	}

	return &zkProof, nil
}

// sendTxWithEspresso authenticates a batch transaction via the BatchAuthenticator contract using
// a TEE-attested EIP-712 signature, then sends the batch data to the BatchInbox address. Both txs
// are submitted through the ordered txmgr queue (auth first, batch second) so they are mined in
// submission order, as required under Holocene, and both stay under MaxPendingTransactions
// (queue.Send blocks when the queue is full). A watcher goroutine collects both receipts and
// emits a single synthetic receipt for the batch txData.
func (l *BatchSubmitter) sendTxWithEspresso(txdata txData, isCancel bool, candidate *txmgr.TxCandidate, queue TxSender[txRef], receiptsCh chan txmgr.TxReceipt[txRef]) {
	transactionReference := txRef{id: txdata.ID(), isCancel: isCancel, isBlob: txdata.daType == DaTypeBlob, daType: txdata.daType, size: txdata.Len()}
	l.Log.Debug("Sending Espresso-enabled L1 transaction", "txRef", transactionReference)

	if l.batchAuth == nil {
		receiptsCh <- txmgr.TxReceipt[txRef]{
			ID:  transactionReference,
			Err: errors.New("no BatchAuthenticator configured"),
		}
		return
	}

	commitment, err := computeCommitment(candidate)
	if err != nil {
		receiptsCh <- txmgr.TxReceipt[txRef]{
			ID:  transactionReference,
			Err: err,
		}
		return
	}
	l.Log.Debug("Computed batch commitment", "txRef", transactionReference, "commitment", hexutil.Encode(commitment[:]))

	signature, err := l.signEIP712Commitment(commitment)
	if err != nil {
		receiptsCh <- txmgr.TxReceipt[txRef]{
			ID:  transactionReference,
			Err: fmt.Errorf("failed to sign transaction: %w", err),
		}
		return
	}

	l.Log.Debug("Signed transaction", "txRef", transactionReference, "commitment", hexutil.Encode(commitment[:]), "sig", hexutil.Encode(signature))

	verifyCandidate, err := l.batchAuth.AuthenticateBatchInfoTx(commitment, signature)
	if err != nil {
		receiptsCh <- txmgr.TxReceipt[txRef]{
			ID:  transactionReference,
			Err: fmt.Errorf("failed to build authenticateBatchInfo transaction: %w", err),
		}
		return
	}

	l.submitAuthenticatedBatch(transactionReference, verifyCandidate, candidate, queue, receiptsCh)
}

// signEIP712Commitment creates an EIP-712 signature for the given commitment using the batcher's private key.
// It reads the verifying contract from l.espressoSession, so it must only be called while a session is active.
func (l *BatchSubmitter) signEIP712Commitment(commitment [32]byte) ([]byte, error) {
	typedData := apitypes.TypedData{
		Types: apitypes.Types{
			"EIP712Domain": []apitypes.Type{
				{Name: "name", Type: "string"},
				{Name: "version", Type: "string"},
				{Name: "chainId", Type: "uint256"},
				{Name: "verifyingContract", Type: "address"},
			},
			"EspressoTEEVerifier": []apitypes.Type{
				{Name: "commitment", Type: "bytes32"},
			},
		},
		PrimaryType: "EspressoTEEVerifier",
		Domain: apitypes.TypedDataDomain{
			Name:              "EspressoTEEVerifier",
			Version:           "1",
			ChainId:           (*math.HexOrDecimal256)(l.RollupConfig.L1ChainID),
			VerifyingContract: l.espressoSession.teeVerifierAddress.String(),
		},
		Message: map[string]interface{}{
			"commitment": commitment,
		},
	}
	// Calculate the hash using go-ethereum's EIP-712 implementation
	hash, _, err := apitypes.TypedDataAndHash(typedData)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate EIP-712 hash: %w", err)
	}

	signature, err := crypto.Sign(hash, l.Config.Espresso.BatcherPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign EIP-712 hash: %w", err)
	}

	// Normalize the recovery ID (v) from 0/1 to 27/28 for Solidity's ECDSA.recover
	// See: https://github.com/ethereum/go-ethereum/issues/19751#issuecomment-504900739
	if signature[64] < 27 {
		signature[64] += 27
	}
	return signature, nil
}

func stripHexPrefix(hexStr string) string {
	if len(hexStr) >= 2 && hexStr[:2] == "0x" {
		return hexStr[2:]
	}
	return hexStr
}
