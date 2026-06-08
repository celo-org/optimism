package superchain

import (
	"math/big"
	"testing"

	gethparams "github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	opparams "github.com/ethereum-optimism/optimism/op-core/params"
	"github.com/ethereum-optimism/optimism/op-service/ptr"
)

func TestOpChainConfig(t *testing.T) {
	t.Run("hardforks and EIP-1559 params", func(t *testing.T) {
		cfg := (&ChainConfig{
			ChainID: 1234,
			Hardforks: HardforkConfig{
				CanyonTime: ptr.New(uint64(10)),
				KarstTime:  ptr.New(uint64(20)),
			},
			Optimism: &OptimismConfig{
				EIP1559Elasticity:        6,
				EIP1559Denominator:       50,
				EIP1559DenominatorCanyon: ptr.New(uint64(250)),
			},
		}).OpChainConfig()
		require.Equal(t, big.NewInt(1234), cfg.ChainID)
		require.Equal(t, big.NewInt(0), cfg.BedrockBlock)
		require.Equal(t, ptr.New(uint64(0)), cfg.RegolithTime)
		require.Equal(t, ptr.New(uint64(10)), cfg.CanyonTime)
		require.Equal(t, ptr.New(uint64(20)), cfg.KarstTime)
		require.Nil(t, cfg.EcotoneTime)
		require.Equal(t, &opparams.OptimismConfig{
			EIP1559Elasticity:        6,
			EIP1559Denominator:       50,
			EIP1559DenominatorCanyon: ptr.New(uint64(250)),
		}, cfg.Optimism)
	})

	t.Run("OP Mainnet starts at its Bedrock-migration block", func(t *testing.T) {
		cfg := (&ChainConfig{ChainID: opparams.OPMainnetChainID}).OpChainConfig()
		require.Equal(t, big.NewInt(opparams.OPMainnetGenesisBlockNum), cfg.BedrockBlock)
		require.Nil(t, cfg.Optimism)
	})

	// Celo: the Cel2 time and the [celo] table reach the chain config and, through it, the
	// go-ethereum config that Celo's op-geth runs.
	t.Run("Celo Cel2 time and base fee floor", func(t *testing.T) {
		cfg := (&ChainConfig{
			ChainID:   1234,
			Hardforks: HardforkConfig{Cel2Time: ptr.New(uint64(30))},
			Celo:      &CeloConfig{EIP1559BaseFeeFloor: 25_000_000_000},
		}).OpChainConfig()
		require.Equal(t, ptr.New(uint64(30)), cfg.Cel2Time)
		require.Equal(t, &opparams.CeloConfig{EIP1559BaseFeeFloor: 25_000_000_000}, cfg.Celo)
		gethCfg := cfg.GethChainConfig()
		require.Equal(t, ptr.New(uint64(30)), gethCfg.Cel2Time)
		require.Equal(t, &gethparams.CeloConfig{EIP1559BaseFeeFloor: 25_000_000_000}, gethCfg.Celo)

		plain := (&ChainConfig{ChainID: 1234}).OpChainConfig()
		require.Nil(t, plain.Cel2Time, "a chain without cel2_time has no Cel2")
		require.Nil(t, plain.Celo, "a chain without a [celo] table has no Celo config")
		require.Equal(t, big.NewInt(0), plain.GingerbreadBlock, "Celo's op-geth activates Gingerbread at genesis on every registry chain")
	})

	// Celo: as Celo's op-geth builds Celo Mainnet's config from the registry.
	t.Run("Celo Mainnet starts at its Cel2-migration block", func(t *testing.T) {
		cfg := (&ChainConfig{ChainID: opparams.CeloMainnetChainID}).OpChainConfig()
		require.Equal(t, big.NewInt(opparams.CeloMainnetGenesisBlockNum), cfg.BedrockBlock)
		require.Equal(t, big.NewInt(21616000), cfg.GingerbreadBlock)
	})
}
