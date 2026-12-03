# CELO Bridging: Migrating from CGT v1 to CGT v2

**Integration and migration guide for bridges, exchanges, wallets, relayers, indexers and explorers**

> [!NOTE]
> **Status: pre-release.** This guide describes the Kulfi network upgrade, which moves CELO from the OP Stack's legacy custom gas token design (**CGT v1**) to **Custom Gas Token v2** (**CGT v2**).
> Values marked **TBD** (dates and the `CeloGasBridgeL1` addresses) will be published before each network upgrades. Celo Sepolia upgrades first and Celo mainnet after it.

## Contents

1. [Summary](#1-summary)
2. [Do I need to act?](#2-do-i-need-to-act)
3. [Key terms](#3-key-terms)
4. [How CELO bridging works today (CGT v1)](#4-how-celo-bridging-works-today-cgt-v1)
5. [How CELO bridging works in CGT v2](#5-how-celo-bridging-works-in-cgt-v2)
6. [Interface reference](#6-interface-reference)
7. [Addresses](#7-addresses)
8. [Events and indexing](#8-events-and-indexing)
9. [The migration, step by step](#9-the-migration-step-by-step)
10. [How to prepare](#10-how-to-prepare)
11. [Code examples](#11-code-examples)
12. [Pitfalls](#12-pitfalls)
13. [FAQ](#13-faq)
14. [Source code and references](#14-source-code-and-references)

---

## 1. Summary

CELO is the gas token of Celo. It exists in two forms:

- **On Ethereum (L1)**: an ERC-20 token.
- **On Celo (L2)**: the native currency, which also has an ERC-20 view called **GoldToken** (token duality).

The native bridge moves CELO between the two. **CGT v2 replaces how that bridge works.** Your balances, the token addresses and token duality stay exactly the same.

| | CGT v1 (today) | CGT v2 (after the upgrade) |
|---|---|---|
| Deposit CELO (Ethereum → Celo) | `OptimismPortal2.depositERC20Transaction()` | `CeloGasBridgeL1.deposit()` |
| Withdraw CELO (Celo → Ethereum) | `L2ToL1MessagePasser.initiateWithdrawal()` with value | `CeloGasBridgeL2.withdraw()` with value |
| Prove and finalize a withdrawal | `OptimismPortal2` | `OptimismPortal2` (same address, same functions) |
| Where L1 CELO is held | `OptimismPortal2` | `CeloGasBridgeL1` |
| Events that carry CELO amounts | Portal events (`TransactionDeposited`, `MessagePassed`) | Standard bridge events (`ERC20BridgeInitiated`, `ERC20BridgeFinalized`) |
| Withdrawal time | About 7 days on mainnet | Unchanged |

The upgrade itself is **one governance transaction** on Ethereum, done while the system is **paused**. It moves all L1 CELO from the portal into the new bridge and upgrades the L1 contracts. Celo nodes then activate the L2 side automatically.

> [!IMPORTANT]
> **A CGT v1 withdrawal that is not finalized on Ethereum before the pause can never be finalized.** Finish all v1 withdrawals before the announced cutoff, and stop starting new ones after it.

---

## 2. Do I need to act?

| You… | Action needed? | What to do |
|---|---|---|
| Hold or use CELO only on Celo (wallets, dApps, payments) | **No** | Nothing. Native CELO and GoldToken work as before. |
| Deposit CELO from Ethereum to Celo through the native bridge | **Yes** | Switch to `CeloGasBridgeL1.deposit()`. Approve the bridge, not the portal. |
| Withdraw CELO from Celo to Ethereum through the native bridge | **Yes** | Switch to `CeloGasBridgeL2.withdraw()`. Finish all v1 withdrawals before the cutoff. |
| Prove or finalize withdrawals for users (relayers) | **Yes** | Same portal functions; the withdrawal message has a new shape (see [5.4](#54-withdrawal-flow-celo--ethereum)). |
| Index deposits, withdrawals or bridge volume | **Yes** | Index `ERC20BridgeInitiated` / `ERC20BridgeFinalized` from the new bridges. |
| Track L1 CELO held by the bridge (TVL, supply) | **Yes** | The escrow moves from `OptimismPortal2` to `CeloGasBridgeL1`. |
| Read `SystemConfig.gasPayingToken()` or `L1Block.gasPayingToken()` | **Yes** | Both stop working. See [6.5](#65-removed-and-changed-functions). |
| Deposit or withdraw CELO and call a contract in the same message | **Yes** | v2 transfers CELO only, without a call. See [12](#12-pitfalls). |
| Bridge other ERC-20 tokens (`L1StandardBridge` / `L2StandardBridge`) | **No** | Unchanged. Expect delays during the pause. |
| Send messages without value through the messengers | **No** | Unchanged. Expect delays during the pause. |
| Run a Celo node | **Yes** | Upgrade to the Kulfi releases before the upgrade. See the Kulfi hardfork notice. |

---

## 3. Key terms

| Term | Meaning |
|---|---|
| **L1** | Ethereum (mainnet, or Sepolia for the Celo Sepolia testnet). |
| **L2** | Celo (mainnet chain ID `42220`, Celo Sepolia chain ID `11142220`). |
| **L1 CELO** | The CELO ERC-20 token on Ethereum. Total supply: 1,000,000,000 CELO. |
| **Native CELO** | CELO on Celo, used to pay gas. |
| **GoldToken** | The ERC-20 interface to native CELO on Celo. Its balance always equals the native balance. |
| **Escrow** | L1 CELO locked on Ethereum. It backs the native CELO in circulation on Celo. |
| **Reserve** | Native CELO held by the `NativeAssetLiquidity` contract on Celo. It backs the L1 CELO in circulation on Ethereum. |
| **Deposit** | Moving CELO from Ethereum to Celo. |
| **Withdrawal** | Moving CELO from Celo to Ethereum. It takes three steps: initiate (L2), prove (L1), finalize (L1). |
| **Pause** | A state of the L1 contracts in which no withdrawal can be proven or finalized. |
| **Activation** | The L2 block where CGT v2 turns on. It follows the L1 upgrade transaction automatically. |

---

## 4. How CELO bridging works today (CGT v1)

In CGT v1, CELO moves through the OP Stack **portal** directly. The portal holds all L1 CELO, and native CELO is created ("minted") on L2 by deposit transactions.

```mermaid
flowchart TB
  U(("User"))
  subgraph L1["Ethereum (L1)"]
    CELO1["L1 CELO (ERC-20)"]
    P["OptimismPortal2<br/>holds all L1 CELO"]
  end
  subgraph L2["Celo (L2)"]
    MP["L2ToL1MessagePasser"]
    N["Native CELO"]
  end
  U -- "deposit: approve + depositERC20Transaction()" --> P
  CELO1 -. "escrowed in" .-> P
  P -- "deposit transaction mints native CELO" --> N
  U -- "withdraw: initiateWithdrawal() with value" --> MP
  MP -- "prove + finalize on the portal,<br/>portal transfers L1 CELO" --> P
  classDef l1 fill:#E8ECFB,stroke:#627EEA,color:#1f2937;
  classDef l2 fill:#FCF6B1,stroke:#E0A93B,color:#1f2937;
  classDef user fill:#ECEFF4,stroke:#4C566A,color:#1f2937;
  class CELO1,P l1;
  class MP,N l2;
  class U user;
```

### 4.1 Deposit (v1)

The user approves the portal and calls:

```solidity
OptimismPortal2.depositERC20Transaction(
    address _to,          // L2 address the deposit transaction calls
    uint256 _mint,        // CELO taken from the caller and minted on L2
    uint256 _value,       // native CELO sent from the L2 sender to _to
    uint64  _gasLimit,    // L2 gas for the call
    bool    _isCreation,
    bytes   _data         // optional calldata for _to
)
```

On L2 this creates a deposit transaction. `_mint` is credited to the **sender** (aliased if the L1 caller is a contract), and `_value` is then sent to `_to` together with `_data`. So a v1 deposit can **move CELO and call a contract in one step**.

### 4.2 Withdrawal (v1)

1. **Initiate on L2.** Call `L2ToL1MessagePasser.initiateWithdrawal(address _target, uint256 _gasLimit, bytes _data)` and send the CELO as the transaction value.
2. **Prove on L1.** Call `OptimismPortal2.proveWithdrawalTransaction(...)` once a dispute game covers the L2 block.
3. **Finalize on L1.** After the proof maturity delay (7 days on mainnet), call `OptimismPortal2.finalizeWithdrawalTransaction(...)`. The portal transfers L1 CELO to `_target` and, if `_data` is set, calls `_target` with it.

### 4.3 Events (v1)

| Chain | Event | Emitted by | Carries the CELO amount? |
|---|---|---|---|
| L1 | `TransactionDeposited` | `OptimismPortal2` | Yes, inside `opaqueData` (`mint`, `value`) |
| L2 | `MessagePassed` | `L2ToL1MessagePasser` | Yes, the `value` field |
| L1 | `WithdrawalProven`, `WithdrawalFinalized` | `OptimismPortal2` | No |

---

## 5. How CELO bridging works in CGT v2

In CGT v2, CELO moves through a **dedicated pair of bridge contracts**. The portal and the messengers only carry messages; they never carry CELO again.

```mermaid
flowchart TB
  subgraph L1["Ethereum (L1)"]
    direction LR
    CELO1["L1 CELO (ERC-20)"]
    B1["CeloGasBridgeL1<br/>escrow"]
    MSG1["L1CrossDomainMessenger"]
    P["OptimismPortal2<br/>messages only"]
    CELO1 -. "escrowed in" .-> B1
    B1 <--> MSG1
    MSG1 <--> P
  end
  subgraph L2["Celo (L2)"]
    direction LR
    MSG2["L2CrossDomainMessenger"]
    B2["CeloGasBridgeL2"]
    LC["LiquidityController"]
    NAL["NativeAssetLiquidity<br/>reserve"]
    MSG2 <--> B2
    B2 -- "mint() / burn()" --> LC
    LC <-- "withdraw() / deposit()" --> NAL
  end
  P <== "deposits ↓ · prove + finalize ↑" ==> MSG2
  classDef l1 fill:#E8ECFB,stroke:#627EEA,color:#1f2937;
  classDef l2 fill:#FCF6B1,stroke:#E0A93B,color:#1f2937;
  classDef bridge fill:#C7CCF5,stroke:#5563DE,stroke-width:2px,color:#1f2937;
  class CELO1,MSG1,P l1;
  class MSG2,LC,NAL l2;
  class B1,B2 bridge;
```

### 5.1 Contracts

| Contract | Chain | Role |
|---|---|---|
| `CeloGasBridgeL1` | L1 | **New.** Entry point for deposits. Holds all L1 CELO (the escrow). Pays out finalized withdrawals. |
| `CeloGasBridgeL2` | L2 | **New** predeploy `0x42000000000000000000000000000000000007ef`. Entry point for withdrawals. Credits deposits. |
| `LiquidityController` | L2 | **New** predeploy. Lets the bridge take native CELO from the reserve and return it. |
| `NativeAssetLiquidity` | L2 | **New** predeploy. Holds the reserve of native CELO. |
| `OptimismPortal2` | L1 | Same address. Rejects any deposit or withdrawal that carries CELO. Proving and finalizing work as before. |
| `L1CrossDomainMessenger` / `L2CrossDomainMessenger` | L1 / L2 | Same addresses. Carry the bridge messages. |
| `L2ToL1MessagePasser` | L2 | Same address. Rejects withdrawals that carry CELO. |
| L1 CELO, GoldToken | L1 / L2 | **Unchanged.** |

### 5.2 Where the CELO is: escrow and reserve

The total supply of CELO is fixed at 1,000,000,000. CGT v2 keeps both sides fully backed:

```mermaid
flowchart LR
  E["Ethereum<br/><b>CeloGasBridgeL1 escrow</b>"] == "backs 1:1" ==> C2["Celo<br/>native CELO in circulation"]
  R["Celo<br/><b>NativeAssetLiquidity reserve</b>"] == "backs 1:1" ==> C1["Ethereum<br/>L1 CELO in circulation"]
  classDef l1 fill:#E8ECFB,stroke:#627EEA,color:#1f2937;
  classDef l2 fill:#FCF6B1,stroke:#E0A93B,color:#1f2937;
  class E,C1 l1;
  class R,C2 l2;
```

- **Deposit:** L1 CELO goes **into** the escrow, and the same amount of native CELO comes **out of** the reserve to the recipient.
- **Withdrawal:** native CELO goes **into** the reserve, and the same amount of L1 CELO comes **out of** the escrow to the recipient.

At the upgrade, all L1 CELO held by the portal moves into the escrow. The reserve starts with **1,000,000,000 CELO minus that amount**, which equals the L1 CELO already in circulation on Ethereum. When no transfer is in flight:

```text
CeloGasBridgeL1 escrow  +  NativeAssetLiquidity reserve  =  1,000,000,000 CELO
```

### 5.3 Deposit flow (Ethereum → Celo)

The user sends **one transaction on Ethereum** (after an approval). The L2 side happens automatically, usually within a few minutes.

```mermaid
sequenceDiagram
  autonumber
  actor U as User (L1)
  participant B1 as CeloGasBridgeL1
  participant M as Messengers + Portal
  participant B2 as CeloGasBridgeL2
  participant LC as LiquidityController
  actor R as Recipient (L2)
  U->>B1: approve(CeloGasBridgeL1, amount) on L1 CELO
  U->>B1: deposit(to, amount, minGasLimit, extraData)
  B1->>B1: take L1 CELO into escrow
  Note over B1: ERC20BridgeInitiated
  B1->>M: sendMessage(finalizeDeposit)
  Note over M: delivered by the chain, no user action
  M->>B2: finalizeDeposit(from, to, amount, extraData)
  B2->>LC: mint(to, amount)
  LC->>R: native CELO (taken from the reserve)
  Note over B2: ERC20BridgeFinalized
```

What to know:

- **Approve `CeloGasBridgeL1`**, not the portal. Approvals given to the portal in v1 do nothing in v2.
- **`minGasLimit`** is the L2 gas for `finalizeDeposit`. Use **200,000**.
- **No contract call.** The recipient gets native CELO as a plain balance increase: no code runs at the recipient, even if it is a contract. `extraData` only appears in events.
- **No address aliasing.** `from` is the L1 caller and `to` is the L2 recipient, exactly as given.
- **If the L2 step fails** (for example, out of gas), the L2 messenger records it as a failed message. Anyone can replay it by calling `L2CrossDomainMessenger.relayMessage(...)` with more gas.

### 5.4 Withdrawal flow (Celo → Ethereum)

A withdrawal still takes **three steps**. Only the first step is new.

```mermaid
sequenceDiagram
  autonumber
  actor U as User (L2)
  participant B2 as CeloGasBridgeL2
  participant LC as LiquidityController
  participant P as OptimismPortal2 (L1)
  participant B1 as CeloGasBridgeL1
  actor R as Recipient (L1)
  U->>B2: withdraw(to, amount, minGasLimit, extraData) with value = amount
  B2->>LC: burn() with value = amount
  Note over LC: native CELO returns to the reserve
  Note over B2: ERC20BridgeInitiated
  Note over U,P: wait for a dispute game that covers the L2 block
  U->>P: proveWithdrawalTransaction(...)
  Note over U,P: wait for proof maturity (7 days on mainnet)
  U->>P: finalizeWithdrawalTransaction(...)
  P->>B1: finalizeWithdrawal(from, to, amount, extraData) via the L1 messenger
  B1->>R: L1 CELO (released from the escrow)
  Note over B1: ERC20BridgeFinalized
```

Anyone can send the prove and finalize transactions; the CELO always goes to `to`.

**The withdrawal message has a new shape.** Relayers and provers read it from the `MessagePassed` event as before, but the fields differ:

| Field | CGT v1 | CGT v2 |
|---|---|---|
| `sender` | The user | `L2CrossDomainMessenger` (`0x4200000000000000000000000000000000000007`) |
| `target` | The recipient | `L1CrossDomainMessenger` |
| `value` | The CELO amount | `0` (the amount is inside `data`) |
| `gasLimit` | Set by the user | Set by the messenger |
| `data` | Optional calldata | `relayMessage(...)`, which calls `CeloGasBridgeL1.finalizeWithdrawal(from, to, amount, extraData)` |

Tools that build proofs from the `MessagePassed` event (such as viem's `getWithdrawals`) handle this without changes.

What to know:

- **`msg.value` must equal `amount`**, or the call reverts.
- **`minGasLimit`** is the L1 gas for `finalizeWithdrawal`. Use **200,000**.
- **No contract call on L1.** The recipient receives L1 CELO through an ERC-20 transfer. `extraData` only appears in events.
- **If finalization runs out of gas inside the messenger**, the portal reverts the whole transaction (`OptimismPortal_L1CDMCallFailed`), so the withdrawal stays finalizable. Send it again with more gas.
- **If the L1 bridge step fails** after the messenger records it, anyone can replay it with `L1CrossDomainMessenger.relayMessage(...)`.

### 5.5 v1 and v2 side by side

| | CGT v1 | CGT v2 |
|---|---|---|
| **Deposit entry point** | `OptimismPortal2.depositERC20Transaction()` | `CeloGasBridgeL1.deposit()` |
| **Deposit approval** | Portal | `CeloGasBridgeL1` |
| **Deposit can call a contract on L2** | Yes | No, transfer only |
| **Withdrawal entry point** | `L2ToL1MessagePasser.initiateWithdrawal()` | `CeloGasBridgeL2.withdraw()` |
| **Withdrawal can call a contract on L1** | Yes | No, transfer only |
| **Prove / finalize** | `OptimismPortal2` | `OptimismPortal2` (unchanged) |
| **L1 CELO held by** | `OptimismPortal2` | `CeloGasBridgeL1` |
| **Native CELO on L2 comes from** | Minted by deposit transactions | Paid from the `NativeAssetLiquidity` reserve |
| **Events with amounts** | `TransactionDeposited`, `MessagePassed` | `ERC20BridgeInitiated`, `ERC20BridgeFinalized` |
| **Timing** | Deposits in minutes, withdrawals about 7 days | Unchanged |

---

## 6. Interface reference

### 6.1 `CeloGasBridgeL1` (Ethereum)

```solidity
// Deposit L1 CELO to Celo. Requires approve(CeloGasBridgeL1, _amount) on L1 CELO first.
function deposit(address _to, uint256 _amount, uint32 _minGasLimit, bytes calldata _extraData) external;

// Views
function celoTokenL1() external view returns (address);   // L1 CELO
function paused() external view returns (bool);           // mirrors SystemConfig.paused()
function escrowSeeded() external view returns (bool);     // true once the upgrade has run
function migratedAmount() external view returns (uint256);// L1 CELO moved from the portal at the upgrade
function deposits(address _localToken, address _remoteToken) external view returns (uint256);
                                                          // tracked escrow: deposits(celoTokenL1, address(0))
```

| Parameter | Meaning |
|---|---|
| `_to` | Recipient on Celo. Must not be zero, `CeloGasBridgeL2` or `L2CrossDomainMessenger` (see [12](#12-pitfalls)). |
| `_amount` | Amount in wei (18 decimals). Must be greater than 0. |
| `_minGasLimit` | L2 gas for crediting the deposit. Recommended: `200000`. |
| `_extraData` | Free-form bytes, passed to the events only. Use `0x` if unused. |

`deposit` reverts with:

| Error | Selector | When |
|---|---|---|
| `CeloGasBridgeL1_NotActivated()` | `0x71a20ddc` | Before the upgrade |
| `CeloGasBridgeL1_Paused()` | `0x43ffa90a` | While the system is paused |
| `CeloGasBridgeL1_NotCgtMode()` | `0x19502a43` | CGT v2 is not enabled |
| `CeloGasBridgeL1_ZeroRecipient()` | `0xea86c6d1` | `_to` is zero |
| `CeloGasBridgeL1_InvalidRecipient()` | `0x69f67d7f` | `_to` is `CeloGasBridgeL1` or `L1CrossDomainMessenger` |
| `CeloGasBridgeL1_ZeroAmount()` | `0x10906cb6` | `_amount` is 0 |
| `CeloGasBridgeL1_Disabled()` | `0x0bc4f4e8` | Any inherited `bridgeERC20*` / `bridgeETH*` function, or sending ETH |

### 6.2 `CeloGasBridgeL2` (Celo)

```solidity
// Withdraw native CELO to Ethereum. Send exactly _amount as msg.value.
function withdraw(address _to, uint256 _amount, uint32 _minGasLimit, bytes calldata _extraData) external payable;

// Views
function celoTokenL1() external view returns (address);  // L1 CELO address, used in events
function otherBridge() external view returns (address);  // CeloGasBridgeL1
```

| Parameter | Meaning |
|---|---|
| `_to` | Recipient on Ethereum. Must not be zero, `CeloGasBridgeL1` or `L1CrossDomainMessenger` (see [12](#12-pitfalls)). |
| `_amount` | Amount in wei. Must be greater than 0 and equal to `msg.value`. |
| `_minGasLimit` | L1 gas for paying out the withdrawal. Recommended: `200000`. |
| `_extraData` | Free-form bytes, passed to the events only. |

`withdraw` reverts with:

| Error | Selector | When |
|---|---|---|
| `Proxy: implementation not initialized` | `0x08c379a0` (string) | Before activation: the predeploy is an empty proxy until then |
| `CeloGasBridgeL2_NotCgtMode()` | `0xa138998c` | CGT v2 is not enabled on L2 |
| `CeloGasBridgeL2_ZeroRecipient()` | `0x5da1ad80` | `_to` is zero |
| `CeloGasBridgeL2_InvalidRecipient()` | `0x3703d38d` | `_to` is `CeloGasBridgeL2` or `L2CrossDomainMessenger` |
| `CeloGasBridgeL2_ZeroAmount()` | `0x08396e3e` | `_amount` is 0 |
| `CeloGasBridgeL2_ValueMismatch()` | `0x25e458e2` | `msg.value != _amount` |
| `CeloGasBridgeL2_Disabled()` | `0x17a8a0c9` | Any inherited `bridgeERC20*` / `bridgeETH*` function, or sending CELO directly |

`CeloGasBridgeL2` is not pausable: withdrawals can start at any time after activation. Proving and finalizing them still requires the L1 system to be unpaused.

### 6.3 `OptimismPortal2` (Ethereum): proving and finalizing

These functions are **unchanged**:

```solidity
function proveWithdrawalTransaction(
    Types.WithdrawalTransaction memory _tx,   // (nonce, sender, target, value, gasLimit, data)
    uint256 _disputeGameIndex,
    Types.OutputRootProof calldata _outputRootProof,
    bytes[] calldata _withdrawalProof
) external;

function finalizeWithdrawalTransaction(Types.WithdrawalTransaction memory _tx) external;
function finalizeWithdrawalTransactionExternalProof(Types.WithdrawalTransaction memory _tx, address _proofSubmitter) external;
```

| Error | Selector | When |
|---|---|---|
| `OptimismPortal_CallPaused()` | `0xb9c3c2ef` | Proving or finalizing while the system is paused |
| `OptimismPortal_NotAllowedOnCGTMode()` | `0xbd58e0a2` | Proving or finalizing a withdrawal with `value > 0` (every CGT v1 withdrawal), or calling `depositTransaction` with ETH |
| `OptimismPortal_L1CDMCallFailed()` | `0x979d93bf` | The messenger call ran out of gas during finalization. Retry with more gas. |

### 6.4 Minimal ABI

```ts
import { parseAbi } from "viem";

export const celoGasBridgeL1Abi = parseAbi([
  "function deposit(address _to, uint256 _amount, uint32 _minGasLimit, bytes _extraData)",
  "function celoTokenL1() view returns (address)",
  "function paused() view returns (bool)",
  "function escrowSeeded() view returns (bool)",
  "event ERC20BridgeInitiated(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData)",
  "event ERC20BridgeFinalized(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData)",
]);

export const celoGasBridgeL2Abi = parseAbi([
  "function withdraw(address _to, uint256 _amount, uint32 _minGasLimit, bytes _extraData) payable",
  "event ERC20BridgeInitiated(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData)",
  "event ERC20BridgeFinalized(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData)",
]);
```

### 6.5 Removed and changed functions

| Function | After the upgrade | Use instead |
|---|---|---|
| `OptimismPortal2.depositERC20Transaction(...)` | **Removed** (call reverts) | `CeloGasBridgeL1.deposit(...)` |
| `OptimismPortal2.depositTransaction(...)` with value | Reverts | Send messages with zero value only |
| `L2ToL1MessagePasser.initiateWithdrawal(...)` with value | Reverts (`L2ToL1MessagePasserCGT_NotAllowedOnCGTMode`, `0xcdfaa111`) | `CeloGasBridgeL2.withdraw(...)` |
| `L1CrossDomainMessenger.sendMessage` / `L2CrossDomainMessenger.sendMessage` with value | Reverts (already rejected in v1) | Zero-value messages only |
| `SystemConfig.gasPayingToken()` | **Removed** | `CeloGasBridgeL1.celoTokenL1()` for the token address, `SystemConfig.isCustomGasToken()` for the mode |
| `L1Block.gasPayingToken()` (L2) | Reverts (`L1BlockCGT: deprecated`) | `L1Block.isCustomGasToken()`, `gasPayingTokenName()`, `gasPayingTokenSymbol()` |

> [!WARNING]
> Before the upgrade, `SystemConfig.isCustomGasToken()` already returns `true` (from the legacy design). To detect that CGT v2 is live, check `CeloGasBridgeL1.escrowSeeded() == true` and `CeloGasBridgeL1.paused() == false` on Ethereum, or `L1Block.isCustomGasToken() == true` on Celo (it returns `false` until activation).

---

## 7. Addresses

Proxy addresses that already exist do not change. Only the `CeloGasBridgeL1` address is new.

### 7.1 Celo mainnet (Ethereum `1` ↔ Celo `42220`)

**Ethereum**

| Contract | Address | Change |
|---|---|---|
| L1 CELO (ERC-20, 18 decimals) | `0x057898f3C43F129a17517B9056D23851F124b19f` | Unchanged |
| **`CeloGasBridgeL1`** | **TBD** | **New** |
| `OptimismPortal2` | `0xc5c5D157928BDBD2ACf6d0777626b6C75a9EAEDC` | Upgraded, same address |
| `L1CrossDomainMessenger` | `0x1AC1181fc4e4F877963680587AEAa2C90D7EbB95` | Upgraded, same address |
| `L1StandardBridge` (other ERC-20s) | `0x9C4955b92F34148dbcfDCD82e9c9eCe5CF2badfe` | Upgraded, same address |
| `SystemConfig` | `0x89E31965D844a309231B1f17759Ccaf1b7c09861` | Upgraded, same address |
| `DisputeGameFactory` | `0xFbAC162162f4009Bb007C6DeBC36B1dAC10aF683` | Upgraded, same address |

### 7.2 Celo Sepolia testnet (Sepolia `11155111` ↔ Celo Sepolia `11142220`)

**Sepolia**

| Contract | Address | Change |
|---|---|---|
| L1 CELO (ERC-20, 18 decimals) | `0x3C7011fD5e6Aed460cAa4985cF8d8Caba435b092` | Unchanged |
| **`CeloGasBridgeL1`** | **TBD** | **New** |
| `OptimismPortal2` | `0x44AE3D41a335a7d05EB533029917aAd35662dcC2` | Upgraded, same address |
| `L1CrossDomainMessenger` | `0x70B0e58E6039831954eDE2EA1e9EF8a51680E4fD` | Upgraded, same address |
| `L1StandardBridge` (other ERC-20s) | `0xEc18a3c30131A0Db4246e785355fBc16E2eAF408` | Upgraded, same address |
| `SystemConfig` | `0x760a5F022C9940f4A074e0030be682F560d29818` | Upgraded, same address |
| `DisputeGameFactory` | `0x57C45d82D1a995F1e135B8D7EDc0a6BB5211cfAA` | Upgraded, same address |

### 7.3 Celo predeploys (same on every Celo network)

| Contract | Address | Change |
|---|---|---|
| **`CeloGasBridgeL2`** | `0x42000000000000000000000000000000000007ef` | **New** |
| **`LiquidityController`** | `0x420000000000000000000000000000000000002a` | **New** |
| **`NativeAssetLiquidity`** (reserve) | `0x4200000000000000000000000000000000000029` | **New** |
| GoldToken (CELO ERC-20 view) | `0x471EcE3750Da237f93B8E339c536989b8978a438` | Unchanged |
| `L2CrossDomainMessenger` | `0x4200000000000000000000000000000000000007` | Upgraded, same address |
| `L2ToL1MessagePasser` | `0x4200000000000000000000000000000000000016` | Upgraded, same address |
| `L1Block` | `0x4200000000000000000000000000000000000015` | Upgraded, same address |
| `L2StandardBridge` (other ERC-20s) | `0x4200000000000000000000000000000000000010` | Unchanged |

---

## 8. Events and indexing

### 8.1 The events that carry CELO amounts

Both bridges emit the standard OP Stack bridge events, with the same signatures and topic hashes as upstream:

```solidity
event ERC20BridgeInitiated(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData);
event ERC20BridgeFinalized(address indexed localToken, address indexed remoteToken, address indexed from, address to, uint256 amount, bytes extraData);
```

| Event | `topic0` |
|---|---|
| `ERC20BridgeInitiated` | `0x7ff126db8024424bbfd9826e8ab82ff59136289ea440b04b39a0df1b03b9cabf` |
| `ERC20BridgeFinalized` | `0xd59c65b35445225835c83f50b6ede06a7be047d22e357073e250d9af537518cd` |

`localToken` is CELO on the emitting chain and `remoteToken` is CELO on the other chain:

| Leg | Emitted by | `localToken` | `remoteToken` |
|---|---|---|---|
| Deposit, initiated | `CeloGasBridgeL1` | L1 CELO | GoldToken |
| Deposit, finalized | `CeloGasBridgeL2` | GoldToken | L1 CELO |
| Withdrawal, initiated | `CeloGasBridgeL2` | GoldToken | L1 CELO |
| Withdrawal, finalized | `CeloGasBridgeL1` | L1 CELO | GoldToken |

The bridges never emit `ETHBridgeInitiated`, `ETHBridgeFinalized`, `ERC20DepositInitiated` or `WithdrawalInitiated`.

### 8.2 Full event trail

A v2 transfer still travels through the messengers and the portal, so their low-level events also appear. Use them to track progress, and the bridge events for amounts. Events are listed in the order they are emitted.

**Deposit**

| Transaction | Contract | Event |
|---|---|---|
| L1: `deposit` | L1 CELO | `Transfer(user → CeloGasBridgeL1)` |
| | `CeloGasBridgeL1` | `ERC20BridgeInitiated` |
| | `OptimismPortal2` | `TransactionDeposited` (mint 0, value 0) |
| | `L1CrossDomainMessenger` | `SentMessage`, `SentMessageExtension1` |
| L2: automatic deposit transaction | `NativeAssetLiquidity` | `LiquidityWithdrawn` |
| | `LiquidityController` | `LiquidityMinted` |
| | `CeloGasBridgeL2` | `ERC20BridgeFinalized` |
| | `L2CrossDomainMessenger` | `RelayedMessage(msgHash)`, or `FailedRelayedMessage(msgHash)` if the step failed |

**Withdrawal**

| Transaction | Contract | Event |
|---|---|---|
| L2: `withdraw` | `NativeAssetLiquidity` | `LiquidityDeposited` |
| | `LiquidityController` | `LiquidityBurned` |
| | `CeloGasBridgeL2` | `ERC20BridgeInitiated` |
| | `L2ToL1MessagePasser` | `MessagePassed` (value 0, contains `withdrawalHash`) |
| | `L2CrossDomainMessenger` | `SentMessage`, `SentMessageExtension1` |
| L1: `proveWithdrawalTransaction` | `OptimismPortal2` | `WithdrawalProven`, `WithdrawalProvenExtension1` |
| L1: `finalizeWithdrawalTransaction` | L1 CELO | `Transfer(CeloGasBridgeL1 → recipient)` |
| | `CeloGasBridgeL1` | `ERC20BridgeFinalized` |
| | `L1CrossDomainMessenger` | `RelayedMessage(msgHash)`, or `FailedRelayedMessage(msgHash)` if the step failed |
| | `OptimismPortal2` | `WithdrawalFinalized(withdrawalHash, success)` |

### 8.3 Linking the two legs of a transfer

- **Deposits:** link the L1 `SentMessage` to the L2 `RelayedMessage` by the cross-domain message hash: `msgHash = Hashing.hashCrossDomainMessageV1(nonce, sender, target, value, minGasLimit, message)`.
- **Withdrawals:** link by `withdrawalHash`, which is in `MessagePassed` (L2), `WithdrawalProven` and `WithdrawalFinalized` (L1).
- **Simple matching:** the bridge events carry the same `from`, `to`, `amount` and `extraData` on both legs, with `localToken` and `remoteToken` swapped. This is good enough for most dashboards. Two transfers with identical fields cannot be told apart this way, so use the hashes above for exact accounting.

### 8.4 Updating an existing indexer

| You index today (v1) | After the upgrade (v2) |
|---|---|
| `TransactionDeposited` with `mint > 0` as a CELO deposit | `ERC20BridgeInitiated` on `CeloGasBridgeL1`. `TransactionDeposited` still appears, but with `mint = 0`. |
| `MessagePassed` with `value > 0` as a CELO withdrawal | `ERC20BridgeInitiated` on `CeloGasBridgeL2`. `MessagePassed` still appears, but with `value = 0`. |
| `WithdrawalFinalized` as CELO paid out | `ERC20BridgeFinalized` on `CeloGasBridgeL1` |
| L1 CELO balance of `OptimismPortal2` as bridged supply | L1 CELO balance of `CeloGasBridgeL1`. The portal balance becomes 0. |
| Native CELO minted by deposit transactions | Native CELO moves out of `NativeAssetLiquidity`. Exclude the reserve when you compute circulating supply on Celo. |

Wait for the usual L1 confirmations before treating an L1 event as final.

---

## 9. The migration, step by step

### 9.1 Timeline

```mermaid
flowchart LR
  A["1. Announcement<br/>dates and addresses published"] --> B["2. v1 withdrawal cutoff<br/>stop starting v1 withdrawals"]
  B --> C["3. Pause<br/>no prove / finalize"]
  C --> D["4. Upgrade<br/>one L1 governance tx"]
  D --> E["5. Activation<br/>automatic on Celo"]
  E --> F["6. Unpause<br/>CGT v2 is live"]
```

| Phase | What happens |
|---|---|
| **1. Announcement** | Celo publishes the dates, the cutoff and the `CeloGasBridgeL1` address. Test on Celo Sepolia. |
| **2. v1 withdrawal cutoff** | The last moment to **start** a v1 withdrawal. It leaves enough time to prove and finalize before the pause (more than 7 days on mainnet). |
| **3. Pause** | The guardian pauses the system. No withdrawal can be proven or finalized. |
| **4. Upgrade** | One governance transaction on Ethereum moves all L1 CELO from the portal into `CeloGasBridgeL1`, upgrades the L1 contracts and enables CGT v2. |
| **5. Activation** | Celo nodes see the upgrade and activate CGT v2 in the L2 block that follows it: new predeploys, upgraded contracts and the funded reserve. |
| **6. Unpause** | After the L2 side is verified, the system is unpaused. CGT v2 is live. |

> [!NOTE]
> If the L2 activation fails, Celo blocks keep being produced without it, the system stays paused, and the activation is retried. Integrators only need to wait for the unpause announcement.

### 9.2 What works in each phase

| Action | Before the pause | Paused, before activation | Activated, still paused | After unpause |
|---|---|---|---|---|
| v1 deposit (`depositERC20Transaction`) | ✅ | ✅ until the upgrade transaction, then ❌ reverts | ❌ reverts | ❌ reverts |
| v2 deposit (`CeloGasBridgeL1.deposit`) | ❌ not active | ❌ | ❌ `Paused` | ✅ |
| Start v1 withdrawal on Celo | ✅ (only before the cutoff) | ⚠️ **accepted but can never finish** | ❌ reverts | ❌ reverts |
| Start v2 withdrawal on Celo | ❌ not active | ❌ not active | ✅ (prove after unpause) | ✅ |
| Prove / finalize any withdrawal | ✅ | ❌ `CallPaused` | ❌ `CallPaused` | ✅ v2 only |
| Other ERC-20 deposits, L1 → L2 messages | ✅ | ✅ | ✅ | ✅ |
| Other ERC-20 withdrawals, L2 → L1 messages | ✅ | Start ✅, finish after unpause | Start ✅, finish after unpause | ✅ |

Two details:

- **Activation follows the upgrade by a few minutes.** Until Celo has processed the Ethereum block with the upgrade transaction, Celo still behaves as in the "Paused, before activation" column. A v1 withdrawal started in that gap is also accepted and can never finish.
- **A v1 deposit is credited only if it lands before the upgrade transaction**, even within the same Ethereum block. A v1 deposit that lands after it reverts, and the CELO stays with the sender.

### 9.3 What happens to transfers in progress

```mermaid
flowchart TD
  W["A v1 CELO withdrawal"] --> Q1{"Finalized on Ethereum<br/>before the pause?"}
  Q1 -- "Yes" --> OK["Done. Nothing to do."]
  Q1 -- "No" --> LOST["It can never be finalized.<br/>Proving or finalizing reverts after the upgrade."]
  D["A v1 CELO deposit"] --> Q2{"Included on Ethereum<br/>before the upgrade tx?"}
  Q2 -- "Yes" --> OK2["Credited on Celo as usual"]
  Q2 -- "No" --> REV["The transaction reverts.<br/>The CELO stays with the sender."]
```

> [!CAUTION]
> **Proving a v1 withdrawal is not enough.** It must be **finalized** before the pause. On mainnet, finalizing needs a proof and then 7 days of proof maturity, so start every v1 withdrawal well before the cutoff.

---

## 10. How to prepare

### Bridges and bridge UIs

- [ ] Add the v2 deposit path: `approve(CeloGasBridgeL1)` + `CeloGasBridgeL1.deposit(...)`.
- [ ] Add the v2 withdrawal path: `CeloGasBridgeL2.withdraw(...)` with `value = amount`.
- [ ] Keep your prove / finalize flow; check that it handles the new withdrawal message ([5.4](#54-withdrawal-flow-celo--ethereum)).
- [ ] Before the cutoff, warn users and block new v1 withdrawals.
- [ ] Disable v1 deposits at the pause, and enable v2 deposits and withdrawals at the unpause.
- [ ] Stop reading `SystemConfig.gasPayingToken()` and `L1Block.gasPayingToken()`.
- [ ] Test the full flow on Celo Sepolia after it upgrades.

### Exchanges and custodians

- [ ] Finalize every pending v1 withdrawal before the pause.
- [ ] Update deposit and withdrawal scripts, and allowances (approve `CeloGasBridgeL1`).
- [ ] Plan for the pause window: no withdrawal can be finalized during it.
- [ ] Check that recipient addresses are controlled by you on the destination chain.

### Relayers and provers

- [ ] Accept withdrawals whose `sender` is `L2CrossDomainMessenger` and whose `target` is `L1CrossDomainMessenger`.
- [ ] Expect `OptimismPortal_CallPaused` during the pause, and retry after the unpause.
- [ ] Handle `OptimismPortal_L1CDMCallFailed` by retrying with a higher gas limit.
- [ ] Stop proving CGT v1 withdrawals after the upgrade; they revert with `OptimismPortal_NotAllowedOnCGTMode`.

### Indexers, explorers and analytics

- [ ] Index `ERC20BridgeInitiated` / `ERC20BridgeFinalized` from both bridges ([8](#8-events-and-indexing)).
- [ ] Move L1 escrow tracking from `OptimismPortal2` to `CeloGasBridgeL1`.
- [ ] Treat `NativeAssetLiquidity` as a reserve, not as circulating supply.
- [ ] Keep v1 parsing for history before the upgrade block.

### Smart contracts that bridge CELO

- [ ] Replace v1 deposit-and-call or withdraw-and-call flows: v2 moves CELO only. If a call is needed, send a separate zero-value messenger message after the transfer ([12](#12-pitfalls)).
- [ ] Do not hardcode the portal as the CELO spender.

### Node operators

- [ ] Upgrade op-node and the execution client to the Kulfi releases before the upgrade transaction. See the Kulfi hardfork notice on docs.celo.org.

---

## 11. Code examples

### 11.1 Deposit with viem

```ts
import { createWalletClient, erc20Abi, http, parseEther } from "viem";
import { mainnet } from "viem/chains";
import { celoGasBridgeL1Abi } from "./abi"; // section 6.4

const CELO_L1 = "0x057898f3C43F129a17517B9056D23851F124b19f";
const BRIDGE_L1 = "0x..."; // CeloGasBridgeL1, published before the upgrade

const l1 = createWalletClient({ account, chain: mainnet, transport: http() });
const amount = parseEther("10");

await l1.writeContract({ address: CELO_L1, abi: erc20Abi, functionName: "approve", args: [BRIDGE_L1, amount] });
await l1.writeContract({
  address: BRIDGE_L1,
  abi: celoGasBridgeL1Abi,
  functionName: "deposit",
  args: [recipientOnCelo, amount, 200_000, "0x"],
});
// Native CELO arrives at recipientOnCelo on Celo automatically.
```

### 11.2 Withdrawal with viem

`celo` must be a viem chain that defines the Celo `portal` and `disputeGameFactory` addresses for the L1 (see [7](#7-addresses)).

```ts
import { getWithdrawals, publicActionsL1, publicActionsL2, walletActionsL1 } from "viem/op-stack";
import { celoGasBridgeL2Abi } from "./abi"; // section 6.4

const BRIDGE_L2 = "0x42000000000000000000000000000000000007ef";

// 1. Initiate on Celo
const hash = await l2Wallet.writeContract({
  address: BRIDGE_L2,
  abi: celoGasBridgeL2Abi,
  functionName: "withdraw",
  args: [recipientOnEthereum, amount, 200_000, "0x"],
  value: amount,
});
const receipt = await l2Public.waitForTransactionReceipt({ hash });

// 2. Prove on Ethereum, once a dispute game covers the L2 block
const { output, withdrawal } = await l1Public.waitToProve({ receipt, targetChain: celo });
const proveArgs = await l2Public.buildProveWithdrawal({ output, withdrawal });
await l1Wallet.proveWithdrawal(proveArgs);

// 3. Finalize on Ethereum, after proof maturity (7 days on mainnet)
await l1Public.waitToFinalize({ targetChain: celo, withdrawalHash: withdrawal.withdrawalHash });
await l1Wallet.finalizeWithdrawal({ targetChain: celo, withdrawal });
// L1 CELO arrives at recipientOnEthereum.
```

Here `l1Public` is extended with `publicActionsL1()`, `l1Wallet` with `walletActionsL1()`, and `l2Public` with `publicActionsL2()`.

### 11.3 Command line (Foundry `cast`)

```bash
# Deposit 1 CELO from Ethereum to Celo
cast send 0x057898f3C43F129a17517B9056D23851F124b19f "approve(address,uint256)" <CELO_GAS_BRIDGE_L1> 1000000000000000000 --private-key <KEY> --rpc-url <ETHEREUM_RPC>
cast send <CELO_GAS_BRIDGE_L1> "deposit(address,uint256,uint32,bytes)" <RECIPIENT_ON_CELO> 1000000000000000000 200000 0x --private-key <KEY> --rpc-url <ETHEREUM_RPC>

# Withdraw 1 CELO from Celo to Ethereum (then prove and finalize on the portal)
cast send 0x42000000000000000000000000000000000007ef "withdraw(address,uint256,uint32,bytes)" <RECIPIENT_ON_ETHEREUM> 1000000000000000000 200000 0x --value 1000000000000000000 --private-key <KEY> --rpc-url https://forno.celo.org

# Is CGT v2 live?
cast call <CELO_GAS_BRIDGE_L1> "escrowSeeded()(bool)" --rpc-url <ETHEREUM_RPC>   # true after the upgrade
cast call <CELO_GAS_BRIDGE_L1> "paused()(bool)" --rpc-url <ETHEREUM_RPC>         # false after the unpause
cast call 0x4200000000000000000000000000000000000015 "isCustomGasToken()(bool)" --rpc-url https://forno.celo.org   # true after activation
```

---

## 12. FAQ

**Will my CELO balance change?**
No. Native balances, GoldToken balances and L1 CELO balances are not touched.

**Do the token addresses change?**
No. L1 CELO and GoldToken keep their addresses. The only new address you need is `CeloGasBridgeL1`.

**Does the total supply of CELO change?**
No. The upgrade moves L1 CELO from the portal into `CeloGasBridgeL1`; nothing is minted or burned.

**Do withdrawals take longer?**
No. Proving and finalizing work exactly as before. On mainnet, finalizing needs 7 days of proof maturity after the proof.

**How long will the pause last?**
It will be announced with the dates. During it, deposits through the new bridge and all withdrawal proofs and finalizations wait.

**I have a v1 withdrawal that is only proven. Is that enough?**
No. It must be finalized before the pause.

**I started a v1 withdrawal after the cutoff. What happens?**
If it cannot be finalized before the pause, it can never be finalized. Do not start v1 withdrawals after the cutoff.

**Can I start a v2 withdrawal before the unpause?**
Yes, once activation has happened. It can be proven and finalized only after the unpause. Most integrations should wait for the unpause announcement.

**Is there a bridge fee?**
No protocol fee. You pay normal gas on each chain.

**Do other ERC-20 tokens change?**
No. `L1StandardBridge` and `L2StandardBridge` work as before, apart from the pause.

---

## 13. Source code and references

All contracts live in [celo-org/optimism](https://github.com/celo-org/optimism) on the **`celo-contracts/v6.0.0`** branch, under `packages/contracts-bedrock`:

| What | Path |
|---|---|
| L1 bridge | [`src/celo/CeloGasBridgeL1.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/celo/CeloGasBridgeL1.sol) |
| L2 bridge | [`src/celo/CeloGasBridgeL2.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/celo/CeloGasBridgeL2.sol) |
| Bridge interfaces | [`interfaces/celo/ICeloGasBridgeL1.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/interfaces/celo/ICeloGasBridgeL1.sol), [`interfaces/celo/ICeloGasBridgeL2.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/interfaces/celo/ICeloGasBridgeL2.sol) |
| L1 bridge ABI | [`snapshots/abi/CeloGasBridgeL1.json`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/snapshots/abi/CeloGasBridgeL1.json) |
| Reserve and controller | [`src/L2/NativeAssetLiquidity.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/L2/NativeAssetLiquidity.sol), [`src/L2/LiquidityController.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/L2/LiquidityController.sol) |
| Portal (CGT v2 rules) | [`src/L1/OptimismPortal2.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/L1/OptimismPortal2.sol) |
| L2 changes | [`src/L2/L2ToL1MessagePasserCGT.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/L2/L2ToL1MessagePasserCGT.sol), [`src/L2/L1BlockCGT.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/L2/L1BlockCGT.sol) |
| Celo predeploy addresses | [`src/celo/CeloPredeploys.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/src/celo/CeloPredeploys.sol) |
| Bridge tests (usage examples) | [`test/celo/CeloGasBridgeL1.t.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/test/celo/CeloGasBridgeL1.t.sol), [`test/celo/CeloGasBridgeL2.t.sol`](https://github.com/celo-org/optimism/blob/celo-contracts/v6.0.0/packages/contracts-bedrock/test/celo/CeloGasBridgeL2.t.sol) |
| Migration scripts | [`scripts/cgt/`](https://github.com/celo-org/optimism/tree/celo-contracts/v6.0.0/packages/contracts-bedrock/scripts/cgt) |

Further reading:

- [OP Stack Custom Gas Token](https://docs.optimism.io/op-stack/features/custom-gas-token)
- [OP Stack Custom Gas Token specification](https://specs.optimism.io/protocol/custom-gas-token/overview.html)
- [OP Stack Upgrade 18 notice](https://docs.optimism.io/notices/archive/upgrade-18)
- [Celo token duality](https://docs.celo.org/operate/specification/token-duality)
