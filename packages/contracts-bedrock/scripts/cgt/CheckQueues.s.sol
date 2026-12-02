// SPDX-License-Identifier: MIT
pragma solidity ^0.8.15;

import { Script } from "forge-std/Script.sol";
import { Vm } from "forge-std/Vm.sol";
import { console2 as console } from "forge-std/console2.sol";

import { IOptimismPortal2 } from "interfaces/L1/IOptimismPortal2.sol";
import { IAnchorStateRegistry } from "interfaces/dispute/IAnchorStateRegistry.sol";
import { IDisputeGame } from "interfaces/dispute/IDisputeGame.sol";
import { IL1Block } from "interfaces/L2/IL1Block.sol";
import { IL2ToL1MessagePasser } from "interfaces/L2/IL2ToL1MessagePasser.sol";
import { GameStatus } from "src/dispute/lib/Types.sol";
import { Predeploys } from "src/libraries/Predeploys.sol";

/// @title CheckQueues
/// @notice Reports whether both bridging queues are empty before the CGT v1 -> v2 migration. It
///         only logs and never reverts; the last line is the verdict.
/// @notice A withdrawal with value that is not finalized before migration can never be paid out:
///         v6 reverts OptimismPortal_NotAllowedOnCGTMode on proving and finalizing it. Pausing the
///         portal does not stop L2 from starting withdrawals, so rerun this until L2 activation.
///         A deposit still being derived mints CELO on L2 after the L1 snapshot is taken, which
///         leaves NativeAssetLiquidity funded from a stale number.
/// @notice Lives outside MigrateV1V2.preflight() because it needs L1 logs and L2 state, and an L1
///         view function can read neither.
contract CheckQueues is Script {
    bytes32 internal constant TRANSACTION_DEPOSITED = keccak256("TransactionDeposited(address,address,uint256,bytes)");
    bytes32 internal constant MESSAGE_PASSED =
        keccak256("MessagePassed(uint256,address,address,uint256,uint256,bytes,bytes32)");

    /// @notice eth_getLogs block range. Celo's public RPC (forno) rejects ranges above 5000.
    uint256 internal constant LOG_CHUNK = 5000;

    struct Withdrawals {
        bool scanned;
        uint256 initiated;
        uint256 firstNonce;
        uint256 missing;
        uint256 proven;
        uint256 unproven;
        uint256 pendingValue;
    }

    function run() external {
        address portal = vm.envAddress("PORTAL_PROXY");
        uint256 l1FromBlock = vm.envUint("L1_FROM_BLOCK");
        uint256 l2FromBlock = vm.envUint("L2_FROM_BLOCK");
        uint256 l1Fork = vm.createFork(vm.envString("L1_RPC_URL"));
        uint256 l2Fork = vm.createFork(vm.envString("L2_RPC_URL"));

        console.log("CheckQueues");
        console.log("  portal                 :", portal);

        console.log("Withdrawal queue");
        vm.selectFork(l2Fork);
        Withdrawals memory w = _checkWithdrawals(portal, l2FromBlock, l1Fork, l2Fork);

        console.log("Deposit queue");
        vm.selectFork(l1Fork);
        (bool depositsScanned, uint256 lastDepositBlock) = _lastDepositBlock(portal, l1FromBlock);
        bool depositsDerived;
        if (depositsScanned) {
            vm.selectFork(l2Fork);
            uint256 l1Origin = IL1Block(Predeploys.L1_BLOCK_ATTRIBUTES).number();
            console.log("  L2 L1Block.number      :", l1Origin);
            depositsDerived = l1Origin >= lastDepositBlock;
            if (depositsDerived) {
                console.log("  OK   deposit queue empty, L2 has derived past the last deposit");
            } else {
                _log(
                    "  WARN deposit queue not empty, L1 blocks with deposits not derived: ", lastDepositBlock - l1Origin
                );
            }
        }

        if (w.scanned && w.missing == 0 && w.proven + w.unproven == 0 && depositsDerived) {
            console.log("OK   both queues empty, safe to migrate");
        } else {
            console.log("WARN not safe to migrate, see WARN and SKIP above");
        }
    }

    /// @notice Scans every withdrawal started on L2 since _fromBlock and lists the ones not
    ///         finalized on L1. Expects the L2 fork selected and leaves it selected.
    /// @notice Completeness: withdrawal nonces are sequential, so the scan must hold every nonce
    ///         from the first one found up to messageNonce(). Earlier ones are before _fromBlock
    ///         and are only counted, not checked.
    function _checkWithdrawals(
        address _portal,
        uint256 _fromBlock,
        uint256 _l1Fork,
        uint256 _l2Fork
    )
        internal
        returns (Withdrawals memory w_)
    {
        uint256 head = vm.getBlockNumber();
        if (_fromBlock > head) {
            _logSkip("L2_FROM_BLOCK", _fromBlock, "L2", head);
            return w_;
        }
        console.log(string.concat("  L2 blocks              : ", vm.toString(_fromBlock), " - ", vm.toString(head)));

        bytes32[] memory topics = new bytes32[](1);
        topics[0] = MESSAGE_PASSED;
        for (uint256 start = _fromBlock; start <= head; start += LOG_CHUNK) {
            Vm.EthGetLogs[] memory logs = vm.eth_getLogs(
                start,
                start + LOG_CHUNK - 1 < head ? start + LOG_CHUNK - 1 : head,
                Predeploys.L2_TO_L1_MESSAGE_PASSER,
                topics
            );
            for (uint256 i = 0; i < logs.length; i++) {
                // The indexed nonce carries a version in its top 16 bits.
                if (w_.initiated == 0) w_.firstNonce = uint240(uint256(logs[i].topics[1]));
                w_.initiated++;
                (uint256 value,,, bytes32 hash) = abi.decode(logs[i].data, (uint256, uint256, bytes, bytes32));

                // eth_getLogs reads the selected fork, so hop to L1 only for the portal reads.
                vm.selectFork(_l1Fork);
                _checkWithdrawal(IOptimismPortal2(payable(_portal)), hash, value, logs[i].blockNumber, w_);
                vm.selectFork(_l2Fork);
            }
        }
        w_.scanned = true;

        uint256 nonce = uint240(IL2ToL1MessagePasser(payable(Predeploys.L2_TO_L1_MESSAGE_PASSER)).messageNonce());
        uint256 older = w_.initiated == 0 ? nonce : w_.firstNonce;
        if (nonce > older + w_.initiated) w_.missing = nonce - older - w_.initiated;

        console.log("  initiated              :", w_.initiated);
        console.log("  finalized              :", w_.initiated - w_.proven - w_.unproven);
        console.log("  proven, not finalized  :", w_.proven);
        console.log("  not proven             :", w_.unproven);
        console.log("  value pending (wei)    :", w_.pendingValue);
        console.log("  older, not checked     :", older);
        if (w_.missing > 0) _log("  WARN withdrawals in range missing from the RPC logs: ", w_.missing);
        if (w_.proven + w_.unproven == 0) {
            console.log("  OK   withdrawal queue empty");
        } else {
            _log("  WARN withdrawal queue not empty, pending withdrawals: ", w_.proven + w_.unproven);
        }
    }

    /// @notice Logs and tallies a withdrawal if it is not finalized. Expects the L1 fork.
    function _checkWithdrawal(
        IOptimismPortal2 _portal,
        bytes32 _hash,
        uint256 _value,
        uint256 _l2Block,
        Withdrawals memory _w
    )
        internal
        view
    {
        if (_portal.finalizedWithdrawals(_hash)) return;

        bool proven = _hasValidProof(_portal, _hash);
        if (proven) _w.proven++;
        else _w.unproven++;
        _w.pendingValue += _value;

        console.log(
            string.concat(
                proven ? "  PENDING proven     " : "  PENDING not proven ",
                vm.toString(_hash),
                " value ",
                vm.toString(_value),
                " (L2 block ",
                vm.toString(_l2Block),
                ")"
            )
        );
    }

    /// @notice True if any proof of the withdrawal can still finalize: its game is not blacklisted,
    ///         not retired and not lost. Skips isGameProper, which is false while the system is paused.
    function _hasValidProof(IOptimismPortal2 _portal, bytes32 _hash) internal view returns (bool) {
        IAnchorStateRegistry registry = _portal.anchorStateRegistry();
        uint256 proofs = _portal.numProofSubmitters(_hash);
        for (uint256 i = 0; i < proofs; i++) {
            (IDisputeGame game,) = _portal.provenWithdrawals(_hash, _portal.proofSubmitters(_hash, i));
            if (
                !registry.isGameBlacklisted(game) && !registry.isGameRetired(game)
                    && game.status() != GameStatus.CHALLENGER_WINS
            ) return true;
        }
        return false;
    }

    /// @notice L1 block of the most recent deposit since _fromBlock, or 0 if none. Scans backwards
    ///         from the head, so it usually stops at the first chunk. Expects the L1 fork.
    function _lastDepositBlock(address _portal, uint256 _fromBlock) internal returns (bool scanned_, uint256 last_) {
        uint256 head = vm.getBlockNumber();
        if (_fromBlock > head) {
            _logSkip("L1_FROM_BLOCK", _fromBlock, "L1", head);
            return (false, 0);
        }
        console.log(string.concat("  L1 blocks              : ", vm.toString(_fromBlock), " - ", vm.toString(head)));

        bytes32[] memory topics = new bytes32[](1);
        topics[0] = TRANSACTION_DEPOSITED;
        for (uint256 end = head;;) {
            uint256 start = end - _fromBlock >= LOG_CHUNK ? end - LOG_CHUNK + 1 : _fromBlock;
            Vm.EthGetLogs[] memory deposits = vm.eth_getLogs(start, end, _portal, topics);
            if (deposits.length > 0) {
                last_ = deposits[deposits.length - 1].blockNumber;
                break;
            }
            if (start == _fromBlock) break;
            end = start - 1;
        }

        if (last_ == 0) console.log("  last deposit L1 block  : none in range");
        else console.log("  last deposit L1 block  :", last_);
        return (true, last_);
    }

    function _logSkip(string memory _var, uint256 _from, string memory _chain, uint256 _head) internal pure {
        console.log(
            string.concat(
                "  SKIP ", _var, " ", vm.toString(_from), " is above the ", _chain, " head ", vm.toString(_head)
            )
        );
    }

    function _log(string memory _message, uint256 _count) internal pure {
        console.log(string.concat(_message, vm.toString(_count)));
    }
}
