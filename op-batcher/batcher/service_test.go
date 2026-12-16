package batcher

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ethereum-optimism/optimism/espresso"
	"github.com/ethereum-optimism/optimism/op-batcher/flags"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-service/txmgr"
)

// TestCheckFallbackAuthConfirmations: the NumConfirmations headroom bound only
// applies when a blob/auto DA batcher can actually emit auth→batch pairs — a
// BatchAuthenticator is configured AND the EspressoTime fork is scheduled.
func TestCheckFallbackAuthConfirmations(t *testing.T) {
	espressoTime := uint64(0)
	// Far enough out that the fork cannot have activated: a scheduled fork switches the
	// send path mid-run, so the bound applies before activation too.
	futureEspressoTime := uint64(1) << 40
	authAddr := common.Address{0x01}

	tests := []struct {
		name          string
		authenticator common.Address
		espressoTime  *uint64
		daType        flags.DataAvailabilityType
		numConfs      uint64
		wantErr       bool
	}{
		{"no authenticator", common.Address{}, &espressoTime, flags.BlobsType, 100, false},
		{"espresso not scheduled", authAddr, nil, flags.BlobsType, 100, false},
		{"calldata exempt", authAddr, &espressoTime, flags.CalldataType, 100, false},
		{"blob within headroom", authAddr, &espressoTime, flags.BlobsType, 25, false},
		{"blob exceeds headroom", authAddr, &espressoTime, flags.BlobsType, 26, true},
		{"auto within headroom", authAddr, &espressoTime, flags.AutoType, 25, false},
		{"auto exceeds headroom", authAddr, &espressoTime, flags.AutoType, 26, true},
		{"espresso scheduled but not active: blob exceeds headroom", authAddr, &futureEspressoTime, flags.BlobsType, 26, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bs := &BatcherService{RollupConfig: &rollup.Config{
				BatchAuthenticatorAddress: test.authenticator,
				EspressoTime:              test.espressoTime,
			}}
			cfg := &CLIConfig{
				DataAvailabilityType: test.daType,
				TxMgrConfig:          txmgr.CLIConfig{NumConfirmations: test.numConfs},
			}
			require.NoError(t, bs.initBatchAuthenticator())
			err := bs.checkFallbackAuthConfirmations(cfg)
			if test.wantErr {
				require.ErrorContains(t, err, "NumConfirmations")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCheckEspressoBatchAuthenticator(t *testing.T) {
	authAddr := common.Address{0x01}

	tests := []struct {
		name          string
		enabled       bool
		authenticator common.Address
		wantErr       bool
	}{
		{"fallback batcher, no authenticator", false, common.Address{}, false},
		{"fallback batcher, authenticator", false, authAddr, false},
		{"espresso batcher, authenticator", true, authAddr, false},
		{"espresso batcher, no authenticator", true, common.Address{}, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bs := &BatcherService{RollupConfig: &rollup.Config{
				BatchAuthenticatorAddress: test.authenticator,
			}}
			cfg := &CLIConfig{Espresso: espresso.CLIConfig{Enabled: test.enabled}}
			require.NoError(t, bs.initBatchAuthenticator())
			err := bs.checkEspressoBatchAuthenticator(cfg)
			if test.wantErr {
				require.ErrorContains(t, err, "BatchAuthenticator")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
