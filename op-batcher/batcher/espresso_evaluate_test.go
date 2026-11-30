package batcher

import (
	"errors"
	"fmt"
	"testing"
	"time"

	espressoClient "github.com/EspressoSystems/espresso-network/sdks/go/client"
	taggedbase64 "github.com/EspressoSystems/espresso-network/sdks/go/tagged-base64"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	"github.com/stretchr/testify/require"
)

// Submission proceeds on success, stops on permanent errors, and retries
// transient or unclassified errors, matching the original worker-pool policy.
func TestEvaluateSubmission(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want JobEvaluation
	}{
		{"success", nil, Handle},
		{"permanent", espressoClient.ErrPermanent, Skip},
		{"permanent wrapped", fmt.Errorf("boom: %w", espressoClient.ErrPermanent), Skip},
		{"ephemeral", espressoClient.ErrEphemeral, RetrySubmission},
		{"ephemeral wrapped", fmt.Errorf("boom: %w", espressoClient.ErrEphemeral), RetrySubmission},
		{"unclassified errors are retried", errors.New("something else"), RetrySubmission},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, evaluateSubmission(tt.err))
		})
	}
}

// TestEvaluateVerification covers evaluateVerification, the pure decision
// function confirmReceipt uses after each receipt-poll attempt: receipt found ->
// Handle (confirmed, done), an expired verification window -> RetrySubmission,
// otherwise -> RetryVerification. Permanent errors take precedence and stop work.
func TestEvaluateVerification(t *testing.T) {
	const maxBlocks = 5
	const safetyTimeout = 5 * time.Minute
	s := &espressoTransactionSubmitter{
		verifyReceiptMaxBlocks:     maxBlocks,
		verifyReceiptSafetyTimeout: safetyTimeout,
	}

	// now is the reference "started" time; recent enough not to trip the safety timeout.
	now := time.Unix(1_000, 0)

	tests := []struct {
		name          string
		err           error
		startHeight   uint64
		currentHeight uint64
		startTime     time.Time
		want          JobEvaluation
	}{
		{"success", nil, 100, 100, now, Handle},
		{"permanent", espressoClient.ErrPermanent, 100, 100, now, Skip},
		{"permanent wrapped", fmt.Errorf("boom: %w", espressoClient.ErrPermanent), 100, 100, now, Skip},
		{"permanent takes precedence over expired window", espressoClient.ErrPermanent, 100, 105, now, Skip},
		{
			name: "within both windows keeps polling",
			err:  espressoClient.ErrEphemeral, startHeight: 100, currentHeight: 104, startTime: now,
			want: RetryVerification,
		},
		{
			name: "block-count timeout re-submits",
			err:  espressoClient.ErrEphemeral, startHeight: 100, currentHeight: 105, startTime: now,
			want: RetrySubmission,
		},
		{
			name: "zero startHeight disables the block-count check",
			// Height tracker hasn't produced a value yet: even a huge currentHeight
			// must not trip the block-count timeout, so we keep polling.
			err: espressoClient.ErrEphemeral, startHeight: 0, currentHeight: 1_000_000, startTime: now,
			want: RetryVerification,
		},
		{
			name: "wall-clock safety timeout re-submits",
			err:  espressoClient.ErrEphemeral, startHeight: 100, currentHeight: 101,
			startTime: now.Add(-2 * safetyTimeout),
			want:      RetrySubmission,
		},

		{
			name: "height addition must not overflow",
			err:  espressoClient.ErrEphemeral, startHeight: ^uint64(0) - 2, currentHeight: ^uint64(0), startTime: now,
			want: RetryVerification,
		},
		{
			name: "height regression keeps polling",
			err:  espressoClient.ErrEphemeral, startHeight: 100, currentHeight: 99, startTime: now,
			want: RetryVerification,
		},
		{
			name: "exact safety deadline keeps polling",
			err:  espressoClient.ErrEphemeral, startHeight: 100, currentHeight: 100, startTime: now.Add(-safetyTimeout),
			want: RetryVerification,
		},
		{
			name: "unclassified error is retried like ephemeral",
			err:  errors.New("something else"), startHeight: 100, currentHeight: 104, startTime: now,
			want: RetryVerification,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, s.evaluateVerification(tt.err, tt.startHeight, tt.currentHeight, tt.startTime, now))
		})
	}
}

// A node-reported hash is accepted only if it is the "TX"-tagged encoding of the
// locally computed commitment.
func TestHashMatchesCommitment(t *testing.T) {
	tx := espressoCommon.Transaction{Namespace: 1, Payload: []byte("batch")}
	otherTx := espressoCommon.Transaction{Namespace: 2}
	commitment, other := tx.Commit(), otherTx.Commit()
	mustHash := func(tag string, value []byte) *espressoCommon.TaggedBase64 {
		h, err := taggedbase64.New(tag, value)
		require.NoError(t, err)
		return h
	}
	tests := []struct {
		name string
		hash *espressoCommon.TaggedBase64
		want bool
	}{
		{"match", mustHash("TX", commitment[:]), true},
		{"nil hash", nil, false},
		{"different commitment", mustHash("TX", other[:]), false},
		{"wrong tag", mustHash("BLOCK", commitment[:]), false},
		{"truncated value", mustHash("TX", commitment[:31]), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, hashMatchesCommitment(tt.hash, commitment))
		})
	}
}
