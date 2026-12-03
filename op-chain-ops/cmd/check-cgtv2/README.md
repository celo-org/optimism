# check-cgtv2

Read-only checks for the initial CGTv2 migration. Supply the rollup config, the actual L2 genesis with its execution fork schedule, the NUT bundle from the candidate client release, and the deployed L1 bridge proxy. The tool verifies the chain IDs and uses the same bundle decoder and funding transaction constructor as op-node.

```bash
COMMON=(
  --rollup "$ROLLUP_JSON"
  --l2-genesis "$L2_GENESIS_JSON"
  --bundle "$CGTV2_NUT_JSON"
  --l1-bridge "$L1_BRIDGE"
  --l1 "$L1_RPC"
  --l2 "$SEQUENCER_RPC"
  --verifier "$VERIFIER_RPC"
)

go run ./op-chain-ops/cmd/check-cgtv2 preflight "${COMMON[@]}"
go run ./op-chain-ops/cmd/check-cgtv2 success "${COMMON[@]}" --l1-tx "$L1_MIGRATION_TX"
go run ./op-chain-ops/cmd/check-cgtv2 fallback "${COMMON[@]}" --l1-tx "$L1_MIGRATION_TX"
```

Set `CHECK_CGTV2_L1_TOKEN`, `CHECK_CGTV2_L2_TOKEN`, or `CHECK_CGTV2_VERIFIER_TOKEN` for Bearer authentication. `CHECK_CGTV2_RPC_TOKEN` applies to endpoints without a role-specific token. Use `--total-supply` in wei for a custom test network whose clients use a different supply. Pass `--start-l2` if the node only has block bodies after a checkpoint. `--verifier` adds an independent safe-chain comparison. The output identifies which nodes were checked.

If the build has a resolved op-node activation profile, the supplied bridge, static bundle hash and total supply must match it. For test networks with an unresolved profile, the checker uses the supplied values and prints a warning about the missing profile check.

## Preflight

The L1 snapshot must have an unseeded bridge wired to the rollup's SystemConfig and Portal. The checker uses the legacy Portal's actual CELO token balance to estimate the amount that will move. It verifies that the L2 parent and the L1 RPC agree on the origin.

The checker checks the CREATE destinations' storage roots with `eth_getProof` and runs the ordered upgrade deposits and dynamic funding deposit on local state forked from that parent. It checks deployment nonces and address collisions, per-deposit gas, proxy upgrades and initializers, bridge and messenger wiring, minter permissions, ownership, token metadata, the completion flag, reserve funding, and preserved fee-vault state. It reports the static bundle hash, projected reserve, and gas usage for each deposit. Compare the bundle hash with the release artifacts for both clients.

This simulation covers the sampled state using the pinned Go EVM. Run it shortly before the migration. A later L1 transfer, origin deposit, or different L2 parent can change the result, and the deployed execution client still has to build the block. The L1 migration must have pause enabled when `seedEscrow` executes. The checker reports the snapshot's pause state separately.

## Success and fallback

Both commands find the first safe L2 block of the finalized L1 origin containing the Portal's `EscrowSeeded`. They verify the L1 Portal implementation change, escrow, pause, and CGT flag as of that origin, authenticate the L1 receipts, and check the exact order and hashes of L1-info and ordinary deposits. They require the safe chain to advance past the activation block. An ordinary deposit included before the migration transaction in the same L1 block is checked like any other origin deposit. The migration receipt must show the recorded CELO transfer from the legacy Portal to the new bridge. The legacy Portal balance must be zero immediately after the migration transaction, accounting for CELO transfers in later transactions in the same block.

`success` checks every upgrade receipt, deployed implementation, proxy, and initialized value. The CGT flag must be set, the reserve must rise by `totalSupply - migratedAmount`, and the fee vault and messenger must preserve their legacy settings. The checker uses the L2 parent header's gas limit as the base. It expects the one-time allowance on the activation block and the base limit on the next block, assuming a steady L2 gas limit across those blocks.

`fallback` checks the normal block gas limit and the L2 state after the origin deposits. The upgrade group must be absent, with the CGT flag, deployment state, proxies, initializer state, and reserve matching that deposits-only execution. Add `--reth-log "$SEQUENCER_EL_LOG"` to also match the failed upgrade attempt to the fallback block's parent.

Both commands use the state at the historical activation block. Run them with an execution RPC that retains the relevant state and receipts. The transaction list checks expect initial CGTv2 activation to run in its own L2 block, with no other protocol upgrade group in that block.
