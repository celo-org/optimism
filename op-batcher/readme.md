# op-batcher

The `op-batcher` is responsible for ensuring data availability. See the [specs](https://specs.optimism.io/protocol/batcher.html).

## Interactions & Dependencies

The `op-batcher` works together with the [sequencer](../op-node/) (which it reads unsafe blocks from), the data availability layer (e.g. Layer 1 or an [Alt DA](../op-alt-da/) layer, which it posts data to), and the [derivation pipeline](../op-node/) (which reads the data from the DA layer and progresses the safe chain).

It depends directly on some code shared with the derivation pipeline, namely the [`ChannelOut`](../op-node/rollup/derive/channel_out.go) implementation(s). It also depends directly on the shared [txmgr](../op-service/txmgr/) module.

## Espresso endpoint configuration

When Espresso is enabled, configure one HTTP(S) query-service endpoint through `--espresso.query-service-url` or `OP_BATCHER_ESPRESSO_QUERY_SERVICE_URL`:

```bash
--espresso.query-service-url=https://espresso-lb.example.com
```

The client uses the configured endpoint for all Espresso requests. Infrastructure behind that endpoint should handle backend selection and failover as needed and provide consistent height, transaction, and range reads. When using multiple backends, keep them sufficiently synchronized; session affinity can reduce cross-backend inconsistencies but does not guarantee freshness. Lagging backends can cause range-read retries or unnecessary transaction resubmission.

Route both submission and query APIs, including `availability/limits`, through the endpoint. Batcher requests retain their configured `--network-timeout` and caller cancellation; streamer polling retains its own deadlines.

## Testing

The batcher has a suite of unit test which can be triggered by running

```
go test ./...
```

from this directory. There are also end-to-end tests in [`op-e2e`](../op-e2e/) which integrate the batcher.

## Architecture

The architecture of this batcher implementation is shown on the left side of the following diagram:

![architecture](./architecture.png)

Batch submitting (writing to the DA layer, in the middle of the diagram) works together with the derivation pipeline (on the right side of the diagram, reading from the DA layer) to progress the safe chain.

The philosophy behind the current architecture is:

- Blocks, channels and frames are kept around for as long as they might be needed, and discarded as soon as they are not needed. They are not moved from one part of state to another.
- We retain block data in a strict order for as long as necessary. We only garbage collect frames, channels and blocks when the safe head moves sufficiently and those structures have done their job.
- When something goes wrong, we rewind the state cursors by the minimal amount we need to get going again.

### Routines

The batcher has up to 4 main concurrent routines:

The `blockLoadingLoop`, which (in the happy path)

1. Queries the sequencer's syncStatus and
   a. (optionally) waits for it to ingest more L1 data before taking action
   b. prunes blocks and channels from its internal state which are no longer required
2. Enqueues unsafe blocks and dequeues safe blocks from the sequencer to the batcher's internal state.
3. Signals to the `publishingLoop` and to the `throttlingLoop` when new blocks are loaded

The `publishingLoop` which

1. Waits for a signal from the `blockLoadingLoop`
2. Enqueues a new channel, if necessary.
3. Processes some unprocessed blocks into the current channel, triggers the compression of the block data and the creation of frames.
4. Sends frames from the channel queue to the DA layer (e.g. to Ethereum L1 as calldata or blob transactions).
5. If there is more transaction data to send, go to 2. Else go to 1.

The `receiptsLoop` which

1. Receives receipts from handlers spawned by the `publishingLoop`.
2. Updates metrics
3. (Conditionally) Modifies the batcher state to cope when a channel times out on chain (see below).

The `throttlingLoop` which

1. Waits for a signal from the `blockLoadingLoop`
2. Calls (potentially multiple) sequencers over RPC and tells them to throttle or unthrottle -- that is, to limit (or not) the amount of L2 data they produce. See the (section below)[#data-availability-backlog]. Each sequencer is throttled in parallel by a separate sub-goroutine (not shown in the below diagram). Additional endpoints, such as builders in a rollup-boost setup, may also be configured to be throttled.

The relationships are shown in this diagram:

```mermaid
architecture-beta

    group seqs(database)[x M]
    service seq(database)[Sequencer] in seqs
    service dalayer(cloud)[DA Layer]

    group bs(server)[BatchSubmitter]
    service blockLoadingLoop(server)[blockLoadingLoop] in bs
    service publishingLoop(server)[publishingLoop] in bs
    service receiptsLoop(server)[receiptsLoop] in bs
    service throttlingLoop(server)[throttlingLoop] in bs

    group h(server)[x N] in bs
    service handler(server)[handler] in h

    blockLoadingLoop:R --> L:publishingLoop
    blockLoadingLoop:B --> T:throttlingLoop
    publishingLoop:R -- L:handler{group}
    handler{group}:B --> T:receiptsLoop

    seq:R -->L:blockLoadingLoop
    seq{group}:B <--L:throttlingLoop

    publishingLoop:T --> B:dalayer
    handler:T <--R:dalayer
```

### State variables

The `blockCursor` state variable tracks the next unprocessed block.
In each channel, the `frameCursor` tracks the next unsent frame.

### Failure Cases

#### Reorgs

When an L2 reorg (safe or unsafe) is detected, the batch submitter will reset its state, and wait for any in flight transactions to be ingested by the verifier nodes before starting work again.

#### Tx Failed

When a Tx fails, an asynchronous receipts handler is triggered. The channel from whence the Tx's frames came has its `frameCursor` rewound, so that all the frames can be resubmitted in order.

> Note: there is an issue with this simple logic. See https://github.com/ethereum-optimism/optimism/issues/13283

#### Channel Times Out

When a Tx is confirmed, an asynchronous receipts handler is triggered. We only update the batcher's state if the channel timed out on chain. In that case, the `blockCursor` is rewound to the first block added to that channel, and the channel queue is cleared out. This allows the batcher to start fresh building a new channel starting from the same block -- it does not need to refetch blocks from the sequencer.

#### AltDA Submission Fails

When an AltDA submission fails, the frames get pushed back into their respective channel, and will be retried in the next tick. If the da-server returns a 503 HTTP error, then failover to ethDA-calldata is triggered for that specific channel. Each channel will independently always first try to submit to EigenDA.

## Design Principles and Optimization Targets

At the current time, the batcher should be optimized for correctness, simplicity and robustness. It is considered preferable to prioritize these properties, even at the expense of other potentially desirable properties such as frugality. For example, it is preferable to have the batcher resubmit some data from time to time ("wasting" money on data availability costs) instead of avoiding that by e.g. adding some persistent state to the batcher.

The batcher can almost always recover from unforeseen situations by being restarted.

Some complexity is permitted, however, for handling data availability switching, so that the batcher is not wasting money for longer periods of time.

### Data Availability Backlog

A chain can potentially experience an influx of large transactions whose data availability requirements exceed the total
throughput of the data availability layer. While this situation might resolve on its own in the long term through the
data availability pricing mechanism, in practice this feedback loop is too slow to prevent a very large backlog of data
from being produced, even at a relatively low cost to whomever is submitting the large transactions. In such
circumstances, the safe head can fall significantly behind the unsafe head, and the time between seeing a transaction
(and charging it a given L1 data fee) and actually posting the transaction to the data availability layer grows larger
and larger. Because DA costs can rise quickly during such an event, the batcher can end up paying far more to post the
transaction to the DA layer than what can be recovered from the transaction's data fee.

To prevent a significant DA backlog, the batcher can instruct the block builder (via op-geth's miner RPC API) to impose
thresholds on the total DA requirements of a single block, and/or the maximum DA requirement of any single
transaction. In the happy case, the batcher instructs the block builder to impose a block-level DA limit of
OP_BATCHER_THROTTLE_ALWAYS_BLOCK_SIZE, and imposes no additional limit on the DA requirements of a single
transaction. But in the case of a DA backlog (as defined by OP_BATCHER_THROTTLE_THRESHOLD), the batcher instructs the
block builder to instead impose a (tighter) block level limit of OP_BATCHER_THROTTLE_BLOCK_SIZE, and a single
transaction limit of OP_BATCHER_THROTTLE_TRANSACTION_SIZE.

### Enhanced DA Throttling Mechanisms

The batcher includes sophisticated throttling mechanisms to manage data availability backlogs and prevent excessive costs during high-load periods. These mechanisms support multiple control strategies, from simple binary throttling to advanced PID control systems.

**Key Features:**
- **Multiple Controller Types**: Step (binary), Linear, Quadratic, and PID controllers
- **Runtime Management**: Switch between controllers via RPC without restarts
- **Dynamic Response**: Automatically adjust throttling intensity based on DA load
- **Multi-endpoint Support**: Throttle sequencers, builders, and other endpoints in parallel
- **Comprehensive Monitoring**: Built-in metrics and diagnostic tools

**Quick Start:**
```bash
# Configure basic throttling
--throttle-threshold=1000000
--throttle-controller-type=quadratic

# Runtime controller inspection
curl -X POST -H "Content-Type: application/json" \
  --data '{"jsonrpc":"2.0","method":"admin_getThrottleController","params":[],"id":1}' \
  http://localhost:8545

# or
cast rpc admin_getThrottleController -r http://localhost:8545
```

**📖 For complete documentation, configuration guides, and troubleshooting, see [Enhanced DA Throttling Mechanisms](./throttling.md)**

### Max Channel Duration

The batcher tries to ensure that batches are posted at a minimum frequency specified by `MAX_CHANNEL_DURATION`. To achieve this, it caches the l1 origin of the last submitted channel, and will force close a channel if the timestamp of the l1 head moves beyond the timestamp of that l1 origin plus `MAX_CHANNEL_DURATION`. When clearing its state, e.g. following the detection of a reorg, the batcher will not clear the cached l1 origin: this way, the regular posting of batches will not be disturbed by events like reorgs.

### Enabling the `admin` API
In the following sections, we make use of the batcher's admin API. This is disabled by default but can be set with `OP_BATCHER_RPC_ENABLE_ADMIN=true` or `--rpc.enable-admin=true`.

### Runtime batcher flushing
It is possible to manually trigger the batcher to post data to the DA layer without restarting it, like so:
```bash
curl -X POST -H "Content-Type: application/json" \
  --data '{"jsonrpc":"2.0","method":"admin_flushBatcher","params":[],"id":1}' \
  http://localhost:8545

# or
cast rpc admin_flushBatcher -r http://localhost:8545
```
The command can either be run on the batcher host machine itself, or remotely by replacing `localhost` with the appropriate remote hostname.

### Espresso batcher handoff

On an Espresso chain the fallback batcher (signing with the `SystemConfig` batcher key) and the TEE batcher (`--espresso.enabled`) take turns publishing. `BatchAuthenticator.activeIsEspresso` decides which of the two the contract will authenticate for, and so which one can make progress.

**`activeIsEspresso` must be `false` from deployment until event-based batch authentication is enforced**, i.e. until `espresso_time + BatchAuthEnforcementDelaySecs` (20 minutes). Both deploy scripts initialize it that way.

Before that boundary, derivation authorizes batches on the L1 sender alone, so only the `SystemConfig` batcher key can publish anything that derives, and the TEE batcher stands down. The fallback starts calling `authenticateBatchInfo` at `espresso_time` — a full grace period early, so batches straddling the boundary stay valid — and that call only succeeds while the flag is `false`. With the flag set it reverts, the reverted auth leg cancels the paired batch leg, and the safe head stalls for the rest of the window while the batcher retries every tick.

Past the boundary the constraint lifts: the fallback keeps event-authenticating indefinitely, so the handoff is not coupled to the fork. To hand off, confirm the TEE batcher has registered with the `BatchAuthenticator` and that the L1 tip is past the boundary, then call `setActiveIsEspresso(true)`. Handing back is the same with `false`.

A `BatchAuthenticator` deployed before the scripts were corrected was initialized with `true`, and needs `setActiveIsEspresso(false)` before `espresso_time` is reached.

The `op_batcher_default_publish_gate` gauge reports, through its `state` label, why a batcher is or is not publishing on each tick (`active`, `awaiting_enforcement`, `mode_inactive`, `key_unauthorized`, `error`). A batcher reporting `active` while `op_batcher_default_batcher_tx_total{stage="submitted"}` stays flat is wedged; one reporting `mode_inactive` or `awaiting_enforcement` is standing down as intended.

## Known issues and future work

Link to [open issues with the `op-batcher` tag](https://github.com/ethereum-optimism/optimism/issues?q=is%3Aopen+is%3Aissue+label%3AA-op-batcher).

The batcher launches L1 transactions in parallel so that it can achieve higher throughput, particularly in situations where there is a large backlog of data which needs to be posted. Sometimes, transactions can get stuck in the L1 mempool. The batcher does have functionality to clear these stuck transactions, but it is not completely reliable.

The automatic data availability switching behavior is a somewhat new feature which may still have some bugs in it.
