package batcher

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-batcher/metrics"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
)

// mockFixedTimeL1Client is an L1Client whose tip header carries a fixed
// timestamp. The embedded bind.ContractBackend satisfies the rest of the
// L1Client interface; only HeaderByNumber is exercised by the gate.
type mockFixedTimeL1Client struct {
	bind.ContractBackend
	time uint64
	// err, when set, fails HeaderByNumber instead of returning the tip.
	err error
}

func (f *mockFixedTimeL1Client) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &types.Header{Number: big.NewInt(0), Time: f.time}, nil
}

func (f *mockFixedTimeL1Client) NonceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (uint64, error) {
	return 0, nil
}

func u64(v uint64) *uint64 { return &v }

type fallbackAuthGateCase struct {
	name         string
	authAddr     common.Address
	espressoTime *uint64
	tipTime      uint64
	want         bool
}

// TestIsFallbackAuthRequired_ForkBoundary locks the batcher's own side of the
// Espresso fork boundary: the fallback batcher must begin authenticating exactly
// at EspressoTime activation and never before, and only when a BatchAuthenticator
// is configured. This is the counterpart to the derivation-side
// TestDataAndHashesFromTxsForkBoundary — a silent divergence here would strand
// batches (auth expected by the verifier but never posted, or posted needlessly).
func TestIsFallbackAuthRequired_ForkBoundary(t *testing.T) {
	const espressoTime = 1000
	authAddr := common.HexToAddress("0x00000000000000000000000000000000000000aa")

	tests := []fallbackAuthGateCase{
		{
			name:         "no authenticator configured is never gated",
			authAddr:     common.Address{},
			espressoTime: u64(espressoTime),
			tipTime:      espressoTime, // even at/after activation
			want:         false,
		},
		{
			name:         "espresso not scheduled is never gated",
			authAddr:     authAddr,
			espressoTime: nil,
			tipTime:      espressoTime,
			want:         false,
		},
		{
			name:         "one second before activation is not gated",
			authAddr:     authAddr,
			espressoTime: u64(espressoTime),
			tipTime:      espressoTime - 1,
			want:         false,
		},
		{
			name:         "exactly at activation is gated",
			authAddr:     authAddr,
			espressoTime: u64(espressoTime),
			tipTime:      espressoTime,
			want:         true,
		},
		{
			name:         "after activation is gated",
			authAddr:     authAddr,
			espressoTime: u64(espressoTime),
			tipTime:      espressoTime + 1,
			want:         true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			l := &BatchSubmitter{}
			l.Log = testlog.Logger(t, log.LevelDebug)
			l.Metr = metrics.NoopMetrics
			l.RollupConfig = &rollup.Config{EspressoTime: test.espressoTime}
			l.Config.NetworkTimeout = time.Second
			l.L1Client = &mockFixedTimeL1Client{time: test.tipTime}
			auth, err := newBatchAuthenticator(test.authAddr, l.L1Client, l.Config.NetworkTimeout)
			require.NoError(t, err)
			l.batchAuth = auth

			got, err := l.isFallbackAuthRequired(context.Background())
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

// TestDispatchAuthenticatedSendTx_CancelBypassesAuth: once fallback auth is required,
// batch txs go through the BatchAuthenticator but cancel txs do not. A cancel replaces a
// tx stuck in the pool and carries no batch data. Routing a blob cancel through auth would
// send a calldata auth tx first, which the pool refuses while the blob tx the cancel is
// meant to replace is still pending.
func TestDispatchAuthenticatedSendTx_CancelBypassesAuth(t *testing.T) {
	newSubmitter := func(t *testing.T) *BatchSubmitter {
		l := newAuthSubmitter(t)
		l.RollupConfig.EspressoTime = u64(0)
		l.Config.NetworkTimeout = time.Second
		l.L1Client = &mockFixedTimeL1Client{time: 1000}
		l.killCtx = context.Background()
		return l
	}

	for name, candidate := range map[string]*txmgr.TxCandidate{
		"calldata cancel": {TxData: []byte{}},
		"blob cancel":     testBlobCandidate(),
	} {
		t.Run(name, func(t *testing.T) {
			l := newSubmitter(t)
			// Canned responses let a regression run the auth path to completion and fail on
			// the assertions below rather than in the fake.
			queue := &fakeTxSender{
				responses: []txmgr.TxReceipt[txRef]{
					{Receipt: receiptWithBlock(100)},
					{Receipt: receiptWithBlock(101)},
				},
			}
			receiptsCh := make(chan txmgr.TxReceipt[txRef], 1)

			handled := l.dispatchAuthenticatedSendTx(testAuthTxData(), true, candidate, queue, receiptsCh)
			l.waitForAuthGroup()

			require.False(t, handled, "a cancel tx must fall through to the plain send path")
			require.Empty(t, queue.sends, "a cancel tx must not be authenticated")
			require.Empty(t, receiptsCh)
		})
	}

	// Control: with the same gate, a batch tx is authenticated.
	t.Run("batch tx", func(t *testing.T) {
		l := newSubmitter(t)
		queue := &fakeTxSender{
			responses: []txmgr.TxReceipt[txRef]{
				{Receipt: receiptWithBlock(100)}, // auth
				{Receipt: receiptWithBlock(101)}, // batch
			},
		}
		receiptsCh := make(chan txmgr.TxReceipt[txRef], 1)

		handled := l.dispatchAuthenticatedSendTx(testAuthTxData(), false, &txmgr.TxCandidate{TxData: []byte("batch")}, queue, receiptsCh)
		l.waitForAuthGroup()

		require.True(t, handled)
		require.Equal(t, 1, queue.pairCalls)
		require.Equal(t, testAuthAddr, *queue.sends[0].candidate.To)
		require.NoError(t, (<-receiptsCh).Err)
	})
}
