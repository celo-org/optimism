package bundle

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-core/genesis"
	opparams "github.com/ethereum-optimism/optimism/op-core/params"
)

// TestEmbeddedGenesesMatchRegistryHash decodes each embedded genesis with the op-core codec and
// computes its block with the chain config built from the registry TOML, whatever config the
// genesis file carries. The block hash must be the registry's L2 genesis hash. OP Mainnet's
// genesis carries a stateHash in place of its alloc, which op-core does not support.
//
// Celo: Celo Mainnet's genesis is block 0 of the Celo L1 it migrated from, not its L2 genesis
// block 31056500. op-core derives the Ethereum fork blocks that its config sets at the
// migration block, but the config also sets daoForkSupport and the file lacks gasLimit and
// difficulty, so op-core rejects it.
func TestEmbeddedGenesesMatchRegistryHash(t *testing.T) {
	for chainID, ch := range Chains {
		t.Run(ch.Network+"/"+ch.Name, func(t *testing.T) {
			t.Parallel()
			data, err := ch.GenesisData()
			require.NoError(t, err)
			var g genesis.Genesis
			err = json.Unmarshal(data, &g)
			if chainID == opparams.OPMainnetChainID {
				require.ErrorContains(t, err, "stateHash")
				return
			}
			// Celo: the first contradiction the codec meets is daoForkSupport.
			if chainID == opparams.CeloMainnetChainID {
				require.ErrorContains(t, err, `chain config key "daoForkSupport" is true,`)
				// The codec cannot hold this genesis, so read the Celo fields of its config
				// directly: the registry config must map to them.
				var raw struct {
					Config struct {
						Cel2Time         *uint64              `json:"cel2Time"`
						GingerbreadBlock *big.Int             `json:"gingerbreadBlock"`
						Celo             *opparams.CeloConfig `json:"celo"`
					} `json:"config"`
				}
				require.NoError(t, json.Unmarshal(data, &raw))
				require.NotNil(t, raw.Config.Cel2Time)
				require.NotNil(t, raw.Config.GingerbreadBlock)
				require.NotNil(t, raw.Config.Celo)
				cfg, err := ch.Config()
				require.NoError(t, err)
				opCfg := cfg.OpChainConfig()
				require.Equal(t, raw.Config.Cel2Time, opCfg.Cel2Time)
				require.Empty(t, cmp.Diff(raw.Config.GingerbreadBlock, opCfg.GingerbreadBlock, bigEq))
				require.Equal(t, raw.Config.Celo, opCfg.Celo)
				return
			}
			require.NoError(t, err)
			cfg, err := ch.Config()
			require.NoError(t, err)
			opCfg := cfg.OpChainConfig()
			// Celo: a Celo chain's registry config must map to the Celo fields of its genesis,
			// whichever of the two schedules Cel2.
			if cfg.Hardforks.Cel2Time != nil || (g.Config != nil && g.Config.Cel2Time != nil) {
				require.NotNil(t, g.Config)
				require.Equal(t, g.Config.Cel2Time, opCfg.Cel2Time)
				require.Empty(t, cmp.Diff(g.Config.GingerbreadBlock, opCfg.GingerbreadBlock, bigEq))
				require.Equal(t, g.Config.Celo, opCfg.Celo)
			}
			g.Config = opCfg
			require.Equal(t, cfg.Genesis.L2.Hash, g.ToBlock().Hash())
		})
	}
}
