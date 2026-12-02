// SPDX-License-Identifier: MIT
pragma solidity ^0.8.15;

import { Script } from "forge-std/Script.sol";
import { Vm } from "forge-std/Vm.sol";
import { console2 as console } from "forge-std/console2.sol";

import { IOptimismPortal2 } from "interfaces/L1/IOptimismPortal2.sol";
import { IL1Block } from "interfaces/L2/IL1Block.sol";
import { Predeploys } from "src/libraries/Predeploys.sol";

/// @title CheckQueues
/// @notice Asserts both bridging queues are empty before the CGT v1 -> v2 migration.
/// @notice A withdrawal carrying value that is not finalized under v1, proven or not, can never be
///         paid out afterwards: v6 reverts OptimismPortal_NotAllowedOnCGTMode on proving and
///         finalizing it. A deposit still being derived mints CELO on L2 after the L1 snapshot is
///         taken, which leaves NativeAssetLiquidity funded from a stale number.
/// @notice Lives outside MigrateV1V2.preflight() because it needs L1 logs and L2 state, and an L1
///         view function can read neither.
contract CheckQueues is Script {
    bytes32 internal constant WITHDRAWAL_PROVEN = keccak256("WithdrawalProven(bytes32,address,address)");
    bytes32 internal constant TRANSACTION_DEPOSITED = keccak256("TransactionDeposited(address,address,uint256,bytes)");
    bytes32 internal constant MESSAGE_PASSED =
        keccak256("MessagePassed(uint256,address,address,uint256,uint256,bytes,bytes32)");

    function run() external {
        address portal = vm.envAddress("PORTAL_PROXY");
        uint256 l1FromBlock = vm.envUint("L1_FROM_BLOCK");
        uint256 l2FromBlock = vm.envUint("L2_FROM_BLOCK");
        uint256 l1Fork = vm.createFork(vm.envString("L1_RPC_URL"));
        uint256 l2Fork = vm.createFork(vm.envString("L2_RPC_URL"));

        console.log("CheckQueues");
        console.log("  portal                 :", portal);
        console.log("  L1 from block          :", l1FromBlock);
        console.log("  L2 from block          :", l2FromBlock);

        console.log("Withdrawal queue");
        vm.selectFork(l1Fork);
        uint256 provenPending = _checkProven(portal, l1FromBlock);
        vm.selectFork(l2Fork);
        uint256 initiatedPending = _checkInitiated(portal, l2FromBlock, l1Fork, l2Fork);
        if (provenPending > 0) {
            _logStatus("  FAIL withdrawal queue not empty, proven withdrawals not finalized: ", provenPending);
        } else if (initiatedPending > 0) {
            _logStatus("  WARN withdrawal queue not empty, withdrawals with value not finalized: ", initiatedPending);
        } else {
            console.log("  OK   withdrawal queue empty");
        }

        console.log("Deposit queue");
        vm.selectFork(l1Fork);
        uint256 lastDepositBlock = _lastDepositBlock(portal, l1FromBlock);
        vm.selectFork(l2Fork);
        uint256 l1Origin = IL1Block(Predeploys.L1_BLOCK_ATTRIBUTES).number();
        console.log("  L2 L1Block.number      :", l1Origin);
        bool depositsDerived = l1Origin >= lastDepositBlock;
        if (depositsDerived) {
            console.log("  OK   deposit queue empty, L2 has derived past the last deposit");
        } else {
            _logStatus(
                "  FAIL deposit queue not empty, L1 blocks with deposits not derived: ", lastDepositBlock - l1Origin
            );
        }

        require(provenPending == 0, "CheckQueues: withdrawal queue not empty");
        require(depositsDerived, "CheckQueues: deposit queue not empty");
        // Warning only: anyone can start a withdrawal, so failing here would let one user block migration.
        if (initiatedPending > 0) {
            _logStatus("WARN withdrawal queue not empty, withdrawals unclaimable after migration: ", initiatedPending);
        } else {
            console.log("OK   both queues empty, safe to migrate");
        }
    }

    /// @notice Counts withdrawals proven on L1 that have not been finalized. Expects the L1 fork.
    // TODO: chunk the scan. Providers cap eth_getLogs ranges, so a mainnet portal spanning millions
    // of blocks needs a l1FromBlock..head loop rather than one call. Note a short FROM_BLOCK fails
    // silently with an empty result, unlike a capped range which errors.
    function _checkProven(address _portal, uint256 _fromBlock) internal returns (uint256 unfinalized_) {
        bytes32[] memory topics = new bytes32[](1);
        topics[0] = WITHDRAWAL_PROVEN;
        Vm.EthGetLogs[] memory proven = vm.eth_getLogs(_fromBlock, block.number, _portal, topics);

        for (uint256 i = 0; i < proven.length; i++) {
            bytes32 hash = proven[i].topics[1];
            if (!IOptimismPortal2(payable(_portal)).finalizedWithdrawals(hash)) {
                unfinalized_++;
                _logPending(hash, "L1", proven[i].blockNumber);
            }
        }

        console.log("  proven on L1           :", proven.length);
        console.log("  proven unfinalized     :", unfinalized_);
    }

    /// @notice Counts withdrawals initiated on L2 that carry value and are not finalized on L1,
    ///         proven or not. Zero-value withdrawals are skipped: v6 still proves and finalizes them.
    ///         Expects the L2 fork and leaves it selected.
    /// @notice Scans L2 in LOG_CHUNK block ranges (default 10000), since providers cap eth_getLogs
    ///         and this range spans the whole L2 history. Each chunk is handled as it arrives, so
    ///         memory stays linear in the log count.
    function _checkInitiated(
        address _portal,
        uint256 _fromBlock,
        uint256 _l1Fork,
        uint256 _l2Fork
    )
        internal
        returns (uint256 unfinalized_)
    {
        bytes32[] memory topics = new bytes32[](1);
        topics[0] = MESSAGE_PASSED;
        uint256 head = block.number;
        uint256 chunk = vm.envOr("LOG_CHUNK", uint256(10_000));
        uint256 initiated;
        uint256 withValue;

        for (uint256 start = _fromBlock; start <= head; start += chunk) {
            Vm.EthGetLogs[] memory logs = vm.eth_getLogs(
                start, start + chunk - 1 < head ? start + chunk - 1 : head, Predeploys.L2_TO_L1_MESSAGE_PASSER, topics
            );
            initiated += logs.length;

            for (uint256 i = 0; i < logs.length; i++) {
                (uint256 value,,, bytes32 hash) = abi.decode(logs[i].data, (uint256, uint256, bytes, bytes32));
                if (value == 0) continue;
                withValue++;

                // eth_getLogs reads the selected fork, so hop to L1 only for the finalized lookup.
                vm.selectFork(_l1Fork);
                if (!IOptimismPortal2(payable(_portal)).finalizedWithdrawals(hash)) {
                    unfinalized_++;
                    _logPending(hash, "L2", logs[i].blockNumber);
                }
                vm.selectFork(_l2Fork);
            }
        }

        console.log("  initiated on L2        :", initiated);
        console.log("  with value             :", withValue);
        console.log("  with value unfinalized :", unfinalized_);
    }

    /// @notice L1 block of the most recent deposit, or 0 if there are none. Expects the L1 fork.
    function _lastDepositBlock(address _portal, uint256 _fromBlock) internal returns (uint256 last_) {
        bytes32[] memory topics = new bytes32[](1);
        topics[0] = TRANSACTION_DEPOSITED;
        Vm.EthGetLogs[] memory deposits = vm.eth_getLogs(_fromBlock, block.number, _portal, topics);
        last_ = deposits.length == 0 ? 0 : deposits[deposits.length - 1].blockNumber;

        console.log("  deposits on L1         :", deposits.length);
        console.log("  last deposit L1 block  :", last_);
    }

    function _logPending(bytes32 _hash, string memory _chain, uint256 _block) internal pure {
        console.log(string.concat("  PENDING ", vm.toString(_hash), " (", _chain, " block ", vm.toString(_block), ")"));
    }

    function _logStatus(string memory _message, uint256 _count) internal pure {
        console.log(string.concat(_message, vm.toString(_count)));
    }
}
