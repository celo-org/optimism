package batcher

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"

	"github.com/ethereum-optimism/optimism/op-service/eth"
)

// envelopeToBlock rebuilds a *types.Block from an execution payload envelope.
//
// The batcher loads L2 blocks as execution payloads, but the Espresso streamer
// (BlockToEspressoBatch) still takes *types.Block, so the Espresso submission
// path converts at this boundary. The header is assembled exactly as
// eth.ExecutionPayloadEnvelope.CheckBlockHash does, and the result is rejected
// if its hash does not match the payload's block hash, so a conversion that
// drifts from the EL's block format fails loudly instead of signing a block
// with a different hash.
func envelopeToBlock(envelope *eth.ExecutionPayloadEnvelope) (*types.Block, error) {
	payload := envelope.ExecutionPayload
	if payload == nil {
		return nil, fmt.Errorf("envelope has no execution payload")
	}

	txs := make(types.Transactions, len(payload.Transactions))
	for i, otx := range payload.Transactions {
		var tx types.Transaction
		if err := tx.UnmarshalBinary(otx); err != nil {
			return nil, fmt.Errorf("decoding tx %d of block %s: %w", i, payload.ID(), err)
		}
		txs[i] = &tx
	}

	hasher := trie.NewStackTrie(nil)
	header := &types.Header{
		ParentHash:       payload.ParentHash,
		UncleHash:        types.EmptyUncleHash,
		Coinbase:         payload.FeeRecipient,
		Root:             common.Hash(payload.StateRoot),
		TxHash:           types.DeriveSha(txs, hasher),
		ReceiptHash:      common.Hash(payload.ReceiptsRoot),
		Bloom:            types.Bloom(payload.LogsBloom),
		Difficulty:       common.Big0,
		Number:           new(big.Int).SetUint64(uint64(payload.BlockNumber)),
		GasLimit:         uint64(payload.GasLimit),
		GasUsed:          uint64(payload.GasUsed),
		Time:             uint64(payload.Timestamp),
		Extra:            payload.ExtraData,
		MixDigest:        common.Hash(payload.PrevRandao),
		BaseFee:          (*uint256.Int)(&payload.BaseFeePerGas).ToBig(),
		BlobGasUsed:      (*uint64)(payload.BlobGasUsed),
		ExcessBlobGas:    (*uint64)(payload.ExcessBlobGas),
		ParentBeaconRoot: envelope.ParentBeaconBlockRoot,
	}

	var withdrawals types.Withdrawals
	if payload.Withdrawals != nil {
		withdrawals = *payload.Withdrawals
	}
	if payload.WithdrawalsRoot != nil { // Isthmus
		header.WithdrawalsHash = payload.WithdrawalsRoot
		header.RequestsHash = &types.EmptyRequestsHash
	} else if payload.Withdrawals != nil { // Canyon
		h := types.DeriveSha(withdrawals, hasher)
		header.WithdrawalsHash = &h
	}

	if got := header.Hash(); got != payload.BlockHash {
		return nil, fmt.Errorf("rebuilt block hash %s does not match payload block hash %s", got, payload.BlockHash)
	}

	body := types.Body{Transactions: txs}
	if payload.Withdrawals != nil {
		body.Withdrawals = withdrawals
	}
	return types.NewBlockWithHeader(header).WithBody(body), nil
}
