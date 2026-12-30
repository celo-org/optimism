package batcher

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	espressoLightClient "github.com/EspressoSystems/espresso-network/sdks/go/light-client"
	espressoStreamers "github.com/EspressoSystems/espresso-streamers/op"
	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/ethereum-optimism/optimism/op-batcher/metrics"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/bigs"
	opcrypto "github.com/ethereum-optimism/optimism/op-service/crypto"
	"github.com/ethereum-optimism/optimism/op-service/dial"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	oplog "github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
)

// EspressoDriverSetup groups all TEE-batcher-specific runtime state plumbed
// from BatcherService into DriverSetup. Defined here to keep the upstream
// Optimism DriverSetup field block compact (see driver.go).
//
// All fields are nil/zero when --espresso.enabled is false except for the
// fallback batcher's ChainSigner/SequencerAddress, which are always populated
// by applyEspressoDriverSetup.
type EspressoDriverSetup struct {
	Client           espressoRuntimeClient
	LightClient      *espressoLightClient.LightclientCaller
	ChainSigner      opcrypto.ChainSigner
	SequencerAddress common.Address
	Attestation      []byte
	// BatchAuth is the BatchAuthenticator binding. NewBatchSubmitter binds it
	// from the rollup config when it is nil.
	BatchAuth *batchAuthenticator
}

// espressoRuntimeClient provides the client methods used by submission workers and the streamer.
type espressoRuntimeClient interface {
	espressoSubmissionClient
	espressoStreamers.EspressoClient
}

// espressoStreamer provides the streamer methods used by the batcher.
type espressoStreamer interface {
	Start(context.Context) error
	Stop()
	Peek(context.Context) *derivation.EspressoBatch
	AdvancePosition()
	SetBatchPosition(eth.L2BlockRef)
}

// batcherL1Adapter wraps the batcher's L1Client to implement espresso.L1Client
// (HeaderHashByNumber + HeaderByNumber + bind.ContractCaller).
type batcherL1Adapter struct {
	L1Client L1Client
}

func (a *batcherL1Adapter) HeaderHashByNumber(ctx context.Context, number *big.Int) (common.Hash, error) {
	h, err := a.L1Client.HeaderByNumber(ctx, number)
	if err != nil {
		return common.Hash{}, err
	}
	return h.Hash(), nil
}

func (a *batcherL1Adapter) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return a.L1Client.HeaderByNumber(ctx, number)
}

func (a *batcherL1Adapter) CodeAt(ctx context.Context, contract common.Address, blockNumber *big.Int) ([]byte, error) {
	return a.L1Client.CodeAt(ctx, contract, blockNumber)
}

func (a *batcherL1Adapter) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return a.L1Client.CallContract(ctx, call, blockNumber)
}

// batcherL2Adapter wraps the batcher's L2 payload source to implement espresso.L2Client.
// The streamer uses it once, at construction, to resolve the block hash of the
// batch position it is anchored to. dial.PayloadSource exposes no header-only
// accessor, so this fetches the full payload and takes its block hash.
type batcherL2Adapter struct {
	PayloadSource dial.PayloadSource
}

func (a *batcherL2Adapter) HeaderHashByNumber(ctx context.Context, number *big.Int) (common.Hash, error) {
	if !number.IsUint64() {
		return common.Hash{}, fmt.Errorf("block number %v out of range", number)
	}
	envelope, err := a.PayloadSource.PayloadByNumber(ctx, bigs.Uint64Strict(number))
	if err != nil {
		return common.Hash{}, err
	}
	return envelope.ExecutionPayload.BlockHash, nil
}

// setupEspressoStreamer constructs the Espresso streamer for a BatchSubmitter that
// is starting up.
//
// Called on start (via newEspressoSession) rather than from NewBatchSubmitter: it waits for the
// rollup node to report a local-safe L2 head, so it needs a context and an L2 node
// that has reached genesis. It also returns an error rather than panicking, which
// construction inside NewBatchSubmitter could not do.
//
// The streamer is anchored at the local-safe head, which waitForLocalSafeHead
// guarantees is at or past --espresso.origin-height-l2, so the streamer never starts
// inside pre-Espresso history (those blocks are the fallback batcher's to submit).
// Gating startup on the caffeination point being local-safe - rather than anchoring
// on the configured height directly - means the anchor hash always comes from the
// derived chain: an unsafe caffeination block could reorg after being cached and
// permanently wedge fork selection. The configured height is never looked up either:
// NewStreamer resolves its anchor block's hash from the L2 client, which fails on
// endpoints that no longer serve the (ever aging) configured height and would wedge
// restarts. --espresso.origin-height-espresso keeps its role: it decides where the
// streamer starts polling HotShot.
func (l *BatchSubmitter) setupEspressoStreamer(ctx context.Context) (*espressoStreamers.Streamer, error) {
	if l.batchAuth == nil {
		return nil, errors.New("no BatchAuthenticator configured")
	}
	anchor, err := l.waitForLocalSafeHead(ctx)
	if err != nil {
		return nil, err
	}

	payloadSource, err := l.EndpointProvider.PayloadSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting the L2 payload source for the Espresso streamer: %w", err)
	}

	// Convert typed nil pointer to untyped nil interface to avoid typed-nil interface panic
	// in confirmEspressoBlockHeight when EspressoLightClient is not configured.
	var lightClientIface espressoStreamers.LightClientCallerInterface
	if l.Espresso.LightClient != nil {
		lightClientIface = l.Espresso.LightClient
	}

	// NewStreamer performs one L2 lookup (its anchor block's hash), so it gets the
	// same per-call bound as every other startup RPC.
	streamerCtx, cancel := context.WithTimeout(ctx, l.Config.NetworkTimeout)
	defer cancel()
	streamer, err := espressoStreamers.NewStreamer(
		streamerCtx,
		l.Espresso.Client,
		&batcherL1Adapter{L1Client: l.L1Client},
		&batcherL2Adapter{PayloadSource: payloadSource},
		lightClientIface,
		l.batchAuth.addr,
		bigs.Uint64Strict(l.RollupConfig.L2ChainID),
		derivation.CreateEspressoBatchUnmarshaler(),
		l.getSyncStatus,
		l.Config.Espresso.PollInterval,
		oplog.ToGeth(l.Log),
		l.Config.Espresso.CaffeinationHeightEspresso,
		anchor.Number,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Espresso streamer: %w", err)
	}

	// Re-anchor on the exact ref we resolved: NewStreamer resolved a hash for the
	// same height, but the sync status is the authoritative view.
	streamer.SetBatchPosition(anchor)
	l.Log.Info("Anchored the Espresso streamer at the local-safe L2 head", "anchor", anchor)
	return streamer, nil
}

const (
	espressoAnchorTimeout       = 1 * time.Minute
	espressoAnchorRetryInterval = 1 * time.Second
	// espressoRegistrationTimeout bounds the registerSigner send (and the
	// attestation-service call feeding it). The send runs while
	// StartBatchSubmitting holds l.mutex, and StopBatchSubmitting needs that
	// mutex before it can cancel killCtx — so an unbounded receipt wait
	// (txmgr.send-timeout defaults to 0) would deadlock graceful shutdown.
	// Sized for L1 inclusion plus fee bumps; on expiry the start fails
	// cleanly via rollbackFailedStart.
	espressoRegistrationTimeout = 10 * time.Minute
)

// waitForLocalSafeHead polls the sync status until it reports a local-safe L2 head at
// or past the caffeination point to anchor the streamer on, giving up after
// espressoAnchorTimeout.
//
// LocalSafeL2 rather than SafeL2 (cross-safe): every streamer anchor must share the
// base computeSyncActions and safeL1Origin derive clearing/pruning from, and cross-safe
// can lag local-safe (see the note in computeSyncActions).
//
// Requiring the caffeination point to be local-safe is what enforces the anchor floor:
// the Espresso batcher refuses to run - with a clean, retryable startup failure - until
// the fallback batcher's pre-activation channels have derived. Blocks at or below
// --espresso.origin-height-l2 are thereby never this batcher's to track, and the
// anchor hash always comes from the derived chain rather than a reorgable unsafe block.
//
// With --espresso.origin-height-l2 unset (zero) there is no floor: the gate only waits
// for a populated local-safe head. That is fine for steady-state restarts (the anchor
// is the derived tip), but a handoff from the fallback batcher must set the flag
// explicitly - nothing derives a handoff height from the rollup config, since
// espresso_time is a timestamp and its L2 block height is not statically known.
func (l *BatchSubmitter) waitForLocalSafeHead(ctx context.Context) (eth.L2BlockRef, error) {
	ctx, cancel := context.WithTimeout(ctx, espressoAnchorTimeout)
	defer cancel()

	ticker := time.NewTicker(espressoAnchorRetryInterval)
	defer ticker.Stop()

	caffeinationL2 := l.Config.Espresso.CaffeinationHeightL2
	for {
		syncStatus, err := l.getSyncStatus(ctx)
		switch {
		case err != nil:
			l.Log.Warn("Failed to fetch sync status to anchor the Espresso streamer, retrying", "err", err)
		case syncStatus.LocalSafeL2 == (eth.L2BlockRef{}):
			l.Log.Warn("Sync status has no local-safe L2 head yet, retrying")
		case syncStatus.LocalSafeL2.Number < caffeinationL2:
			l.Log.Warn("Local-safe L2 head has not reached the caffeination point yet, retrying",
				"localSafeL2", syncStatus.LocalSafeL2.Number, "caffeinationL2", caffeinationL2)
		default:
			return syncStatus.LocalSafeL2, nil
		}

		select {
		case <-ticker.C:
		case <-ctx.Done():
			return eth.L2BlockRef{}, fmt.Errorf(
				"no local-safe L2 head at or past the caffeination point (%d) to anchor the Espresso streamer within %s (safe to retry once activation has been derived from L1): %w",
				caffeinationL2, espressoAnchorTimeout, ctx.Err())
		}
	}
}

// espressoSession is the Espresso state owned by one StartBatchSubmitting run.
// It is built in full before being published to l.espressoSession, and dropped as a
// whole on stop, so a partially built or stale session is unrepresentable.
type espressoSession struct {
	streamer  espressoStreamer
	submitter *espressoTransactionSubmitter
	// teeVerifierAddress is the EIP-712 verifying contract for batch
	// commitments; zero when no BatchAuthenticator is configured.
	teeVerifierAddress common.Address
}

// rollbackFailedStart undoes the startup state set at the top of StartBatchSubmitting
// (running flag, shutdown/kill contexts) so a failed start does not wedge later
// attempts behind "batcher is already running". Espresso starts also roll back
// failures before session setup; non-Espresso starts retain upstream behavior.
// Caller must hold l.mutex.
func (l *BatchSubmitter) rollbackFailedStart() {
	l.cancelShutdownCtx()
	l.cancelKillCtx()
	l.running = false
}

// stopEspressoSession stops the session's streamer and drops the session, so the
// next start reaches clearState session-free. Must run after l.wg.Wait(): every
// reader of l.espressoSession runs on a goroutine tracked by l.wg.
func (l *BatchSubmitter) stopEspressoSession() {
	if l.espressoSession == nil {
		return
	}
	l.espressoSession.streamer.Stop()
	l.espressoSession = nil
}

// newEspressoSession builds the Espresso state for one run: it constructs the
// streamer, registers the batcher with the BatchAuthenticator contract, resolves
// the TEE verifier address, starts the streamer, and spawns the Espresso
// transaction submitter. It returns nil on any error, leaving nothing to unwind.
func (l *BatchSubmitter) newEspressoSession() (*espressoSession, error) {
	streamer, err := l.setupEspressoStreamer(l.shutdownCtx)
	if err != nil {
		return nil, fmt.Errorf("could not set up the Espresso streamer: %w", err)
	}

	regCtx, cancelReg := context.WithTimeout(l.killCtx, espressoRegistrationTimeout)
	defer cancelReg()
	if err := l.registerBatcher(regCtx); err != nil {
		return nil, fmt.Errorf("could not register with BatchAuthenticator contract: %w", err)
	}

	// Resolve the TEE verifier address from the BatchAuthenticator contract.
	teeVerifierAddress, err := l.resolveTEEVerifierAddress(l.killCtx)
	if err != nil {
		return nil, fmt.Errorf("could not resolve TEE verifier address: %w", err)
	}

	// The streamer drives itself from its own poll loops, so it is started here rather
	// than being pumped by espressoBatchLoadingLoop. Bound to shutdownCtx so it stops
	// fetching before the publish path winds down. Kept as the last setup step that
	// can fail, so a setup error never has running poll loops to unwind.
	if err := streamer.Start(l.shutdownCtx); err != nil {
		return nil, fmt.Errorf("could not start the Espresso streamer: %w", err)
	}

	submitter := NewEspressoTransactionSubmitter(
		WithContext(l.shutdownCtx),
		WithEspressoLogger(l.Log),
		WithEspressoMetrics(l.Metr),
		WithWaitGroup(l.wg),
		WithEspressoSubmissionClient(l.Espresso.Client),
		WithEspressoNetworkTimeout(l.Config.NetworkTimeout),
		WithVerifyReceiptMaxBlocks(l.Config.Espresso.VerifyReceiptMaxBlocks),
		WithVerifyReceiptSafetyTimeout(l.Config.Espresso.VerifyReceiptSafetyTimeout),
		WithVerifyReceiptRetryDelay(l.Config.Espresso.VerifyReceiptRetryDelay),
	)
	submitter.Start()

	return &espressoSession{
		streamer:           streamer,
		submitter:          submitter,
		teeVerifierAddress: teeVerifierAddress,
	}, nil
}

// startEspressoLoops starts the four Espresso-specific batcher goroutines (in
// addition to the upstream receiptsLoop and publishingLoop), which read
// l.espressoSession. Replaces the upstream three-goroutine pattern when
// --espresso.enabled is set.
func (l *BatchSubmitter) startEspressoLoops(receiptsCh chan txmgr.TxReceipt[txRef], publishSignal chan pubInfo, unsafeBytesUpdated chan int64) {
	l.wg.Add(4)
	go l.receiptsLoop(l.wg, receiptsCh) // ranges over receiptsCh channel
	go l.espressoBatchQueueingLoop(l.shutdownCtx, l.wg)
	go l.espressoBatchLoadingLoop(l.shutdownCtx, l.wg, publishSignal, unsafeBytesUpdated) // sends on unsafeBytesUpdated (if throttling enabled) and publishSignal. Closes them both when done
	go l.publishingLoop(l.killCtx, l.wg, receiptsCh, publishSignal)                       // ranges over publishSignal, spawns routines which send on receiptsCh. Closes receiptsCh when done.
}

// shouldSkipPublishForActiveSeq returns true if publishStateToL1 should skip
// publishing this tick, and records the gate's state in the publish_gate
// metric. Batch-submission ownership is keyed on the verifier's enforcement
// boundary (derive.IsEspressoAuthEnforced at the L1 tip time): pre-enforcement,
// only sender-authenticated batches from the SystemConfig batcher key derive,
// so the fallback batcher publishes unconditionally — without consulting
// activeIsEspresso, which cannot confer ownership here — and the TEE batcher
// stands down rather than burn L1 fees on batches every verifier drops. That
// leaves the fallback as the only possible publisher before enforcement, which
// is why activeIsEspresso must be false until the boundary: with it set, the
// fallback's authenticateBatchInfo call reverts and takes the paired batch leg
// with it. See op-batcher/readme.md. Once enforced, the flag is consulted
// normally, and activeIsEspresso plus the sender-identity check decide (see
// checkBatcherActive).
//
// Deciding on the tip time is safe on both sides of the boundary: enforcement
// is monotone and a batch published now lands after the tip, and a fallback
// batch straddling the boundary stays valid because the fallback
// event-authenticates from fork time (see isFallbackAuthRequired; the grace
// window exists to cover exactly this inclusion delay).
func (l *BatchSubmitter) shouldSkipPublishForActiveSeq(ctx context.Context) bool {
	state := l.evaluatePublishGate(ctx)
	l.Metr.RecordPublishGateState(state)
	return state != metrics.PublishGateActive
}

// evaluatePublishGate evaluates the gate and reports why it decided as it did,
// so the reason reaches the publish_gate metric rather than only the logs. It
// fails closed: if any gate input cannot be evaluated it reports
// PublishGateError and the publish is retried on the next tick. Repeated
// failures are throttled through degradedLog, as a fallback batcher started
// before the BatchAuthenticator is deployed fails on every tick.
func (l *BatchSubmitter) evaluatePublishGate(ctx context.Context) metrics.PublishGateState {
	if l.batchAuth == nil {
		return metrics.PublishGateActive
	}
	enforced, err := l.isBatchAuthEnforcedAtTip(ctx)
	if err != nil {
		l.degradedLog.Warn(l.Log, "publishGate/boundary",
			"Failed to evaluate the batch-auth enforcement boundary, skipping publish", "err", err)
		return metrics.PublishGateError
	}
	l.degradedLog.Clear(l.Log, "publishGate/boundary", "Batch-auth enforcement boundary readable again")
	if !enforced {
		if l.Config.Espresso.Enabled {
			l.Log.Debug("Event-based batch auth is not enforced at the L1 tip yet, leaving publishing to the fallback batcher")
			return metrics.PublishGateAwaitingEnforcement
		}
		return metrics.PublishGateActive
	}
	state, err := l.checkBatcherActive(ctx)
	if err != nil {
		l.degradedLog.Warn(l.Log, "publishGate/activeCheck",
			"Failed to check if batcher is active, skipping publish", "err", err)
		return metrics.PublishGateError
	}
	l.degradedLog.Clear(l.Log, "publishGate/activeCheck", "Batcher active-check reads recovered")
	return state
}

// isBatchAuthEnforcedAtTip reports whether event-based batch authentication is
// enforced at the current L1 tip. Enforcement is monotone in time, so the first
// true observation is memoized and later calls skip the tip fetch — the gate
// runs every publish tick, forever. An unscheduled fork never enforces and is
// answered without any RPC.
//
// An L1 reorg cannot invalidate the memo. L1 block timestamps follow the slot
// clock, so once a tip at or past the boundary has been observed, every block
// built afterwards — on any fork, including one that replaces that tip — is
// also past it. A batch published after the memo is set therefore always lands
// in a block where enforcement holds, which is what the gate decides on.
func (l *BatchSubmitter) isBatchAuthEnforcedAtTip(ctx context.Context) (bool, error) {
	if l.batchAuthEnforced.Load() {
		return true, nil
	}
	if l.RollupConfig.EspressoTime == nil {
		return false, nil
	}
	tip, err := l.l1Tip(ctx)
	if err != nil {
		return false, fmt.Errorf("fetching the L1 tip for the enforcement boundary: %w", err)
	}
	if !derive.IsEspressoAuthEnforced(l.RollupConfig, tip.Time) {
		return false, nil
	}
	if l.batchAuthEnforced.CompareAndSwap(false, true) {
		l.Log.Info("Event-based batch authentication is now enforced at the L1 tip", "tipTime", tip.Time)
	}
	return true, nil
}

// espressoReanchorTarget fetches the local-safe L2 head the Espresso streamer
// must be re-anchored to when clearState resets the channel manager. clearState
// calls it BEFORE clearing anything so the clear and the re-anchor are atomic:
// clearing first and fetching after would, on a transient fetch failure, leave
// an emptied channel manager with the streamer still at its old cursor, and the
// blocks in between would only be recovered once computeSyncActions notices the
// gap - or not at all while the streamer has nothing to serve.
//
// Reports ok=false when the sync status cannot be fetched or reports a zeroed
// LocalSafeL2: the caller must retry the whole clear rather than perform it
// partially. Reports a nil target (and ok=true) when there is nothing to
// re-anchor: no session, as with --espresso.enabled unset or on the startup
// path, where clearState runs before the session is published.
func (l *BatchSubmitter) espressoReanchorTarget(ctx context.Context) (target *eth.L2BlockRef, ok bool) {
	if l.espressoSession == nil {
		return nil, true
	}
	syncStatus, err := l.getSyncStatus(ctx)
	if err != nil {
		l.Log.Warn("Failed to fetch sync status to re-anchor the Espresso streamer, will retry the clear", "err", err)
		return nil, false
	}
	// Mirror the zero-field guards in computeSyncActions and nextBlockRange:
	// op-node has transiently reported statuses with individual fields zeroed
	// while the rest are populated. A zero LocalSafeL2 would re-anchor the
	// streamer at genesis and re-serve derived history.
	if isZero(syncStatus.LocalSafeL2) {
		l.Log.Warn("Sync status reports a zeroed LocalSafeL2, cannot re-anchor the Espresso streamer, will retry the clear")
		return nil, false
	}
	return &syncStatus.LocalSafeL2, true
}
