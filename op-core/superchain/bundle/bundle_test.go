package bundle

import (
	"math/big"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/common"
	gethparams "github.com/ethereum/go-ethereum/params"
	gethsuperchain "github.com/ethereum/go-ethereum/superchain"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	opparams "github.com/ethereum-optimism/optimism/op-core/params"
	"github.com/ethereum-optimism/optimism/op-core/superchain"
)

func TestGetChain(t *testing.T) {
	t.Run("OP Mainnet found", func(t *testing.T) {
		chain, err := GetChain(10)
		require.NoError(t, err)
		require.NotNil(t, chain)
	})

	// Celo: Celo Mainnet must be in the bundle — op-node --network=celo-mainnet resolves here.
	t.Run("Celo Mainnet present", func(t *testing.T) {
		chain, err := GetChain(42220)
		require.NoError(t, err)
		require.NotNil(t, chain)
		cfg, err := chain.Config()
		require.NoError(t, err)
		require.EqualValues(t, 42220, cfg.ChainID)
		require.NotNil(t, cfg.Hardforks.Cel2Time, "celo mainnet config must carry cel2_time")
	})

	t.Run("unknown chain", func(t *testing.T) {
		chain, err := GetChain(1234567890)
		require.ErrorIs(t, err, superchain.ErrUnknownChain)
		require.Nil(t, chain)
	})
}

func TestGetSuperchain(t *testing.T) {
	mainnet, err := GetSuperchain("mainnet")
	require.NoError(t, err)

	require.Equal(t, "Mainnet", mainnet.Name)
	require.Equal(t, common.HexToAddress("0x95703e0982140D16f8ebA6d158FccEde42f04a4C"), mainnet.SuperchainConfigAddr)
	require.Equal(t, common.HexToAddress("0xA8447329e52F64AED2bFc9E7a2506F7D369f483a"), mainnet.SaferSafesAddr)
	require.Equal(t, uint64(1764691201), *mainnet.Hardforks.JovianTime)
	require.EqualValues(t, 1, mainnet.L1.ChainID)

	_, err = GetSuperchain("not a network")
	require.Error(t, err)
}

// bigEq compares big.Ints by value: a decoded zero and big.NewInt(0) differ in their internal
// representation.
var bigEq = cmp.Comparer(func(a, b *big.Int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Cmp(b) == 0
})

// TestCeloChainConfigsMatchOpGeth checks that op-core builds the go-ethereum chain config of each
// Celo registry chain exactly as Celo's op-geth builds it from the same registry entry.
func TestCeloChainConfigsMatchOpGeth(t *testing.T) {
	for _, chainID := range []uint64{opparams.CeloMainnetChainID, gethparams.CeloSepoliaChainID} {
		chain, err := GetChain(chainID)
		require.NoError(t, err)
		t.Run(chain.Network+"/"+chain.Name, func(t *testing.T) {
			cfg, err := chain.Config()
			require.NoError(t, err)
			// Re-read the registry entry with op-geth's registry types.
			entry, err := toml.Marshal(cfg)
			require.NoError(t, err)
			var gethEntry gethsuperchain.ChainConfig
			require.NoError(t, toml.Unmarshal(entry, &gethEntry))

			want, err := gethparams.LoadOPStackChainConfig(&gethEntry)
			require.NoError(t, err)
			require.Empty(t, cmp.Diff(want, cfg.OpChainConfig().GethChainConfig(), bigEq))
		})
	}
}
