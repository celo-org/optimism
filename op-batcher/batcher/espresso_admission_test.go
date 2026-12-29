package batcher

// Admission tests exercise structural validation before caching and the real
// SDK callback path using staged responses and shared batcher/auth helpers.

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"

	espressoLightClient "github.com/EspressoSystems/espresso-network/sdks/go/light-client"
	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	v0_3 "github.com/EspressoSystems/espresso-network/sdks/go/types/v0/v0_3"
	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/bigs"
	"github.com/ethereum-optimism/optimism/op-service/eth"
)

func encodeSignedEspressoBatch(t *testing.T, batch *derivation.EspressoBatch, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	encoded, err := rlp.EncodeToBytes(batch)
	require.NoError(t, err)
	signature, err := crypto.Sign(crypto.Keccak256(encoded), key)
	require.NoError(t, err)
	return append(signature, encoded...)
}

// Each height request follows the previous range's processing, so the test can
// inspect the real SDK cache before allowing the next payload to arrive.
type stagedStreamerClient struct {
	contextErrorEspressoClient
	heights  chan chan uint64
	payloads []espressoCommon.Transaction
}

func (c *stagedStreamerClient) FetchLatestBlockHeight(ctx context.Context) (uint64, error) {
	reply := make(chan uint64, 1)
	select {
	case c.heights <- reply:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case height := <-reply:
		return height, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (c *stagedStreamerClient) FetchNamespaceTransactionsInRange(_ context.Context, from, until, _ uint64) ([]espressoCommon.NamespaceTransactionsRangeData, error) {
	if from > until || until > uint64(len(c.payloads)) {
		return nil, fmt.Errorf("unexpected HotShot range [%d, %d)", from, until)
	}
	var blocks []espressoCommon.NamespaceTransactionsRangeData
	for _, payload := range c.payloads[from:until] {
		blocks = append(blocks, espressoCommon.NamespaceTransactionsRangeData{Transactions: []espressoCommon.Transaction{payload}})
	}
	return blocks, nil
}

func (*stagedStreamerClient) FetchHeadersByRange(_ context.Context, from, until uint64) ([]espressoCommon.HeaderImpl, error) {
	var headers []espressoCommon.HeaderImpl
	for height := from; height < until; height++ {
		headers = append(headers, espressoCommon.HeaderImpl{Header: &v0_3.Header{
			Height: height, L1Finalized: &espressoCommon.L1BlockInfo{Number: genesisL1Origin},
		}})
	}
	return headers, nil
}

type streamerValidationL1Client struct {
	*fakeL1Client
	*mockAuthBackend
	origin *types.Header
}

func (c *streamerValidationL1Client) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return c.origin, nil
}

// Admission accepts recognized transaction encodings and rejects proven faults,
// while retaining ambiguous L1-info and ErrTxTypeNotSupported failures.
func TestEspressoBatchAdmissionRejectsMalformedEncoding(t *testing.T) {
	unsupported := hexutil.Bytes{0x7f, 0xc0}
	var tx types.Transaction
	require.ErrorIs(t, tx.UnmarshalBinary(unsupported), types.ErrTxTypeNotSupported)
	valid, err := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1), Gas: 21_016,
		GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(100), To: &common.Address{1}, Data: []byte{0x01}}).MarshalBinary()
	require.NoError(t, err)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	for _, scenario := range []struct {
		name      string
		ambiguous bool
		txs       []hexutil.Bytes
		mutate    func(*derivation.EspressoBatch)
		wantErr   string
	}{
		{name: "valid"},
		{name: "valid nonempty transaction encoding", txs: []hexutil.Bytes{valid}},
		{name: "ambiguous L1-info", ambiguous: true},
		{name: "unsupported transaction", txs: []hexutil.Bytes{unsupported}},
		{name: "unsupported transaction and ambiguous L1-info", ambiguous: true, txs: []hexutil.Bytes{unsupported}},
		{name: "malformed transaction and ambiguous L1-info", ambiguous: true, txs: []hexutil.Bytes{{0x01}}, wantErr: "could not decode tx"},
		{name: "unsupported transaction before malformed transaction", txs: []hexutil.Bytes{unsupported, {0x01}}, wantErr: "could not decode tx 1"},
		{name: "inconsistent parent with unsupported transaction", ambiguous: true, txs: []hexutil.Bytes{unsupported},
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.ParentHash = common.Hash{0xff} }, wantErr: "parent hash"},
		{name: "inconsistent timestamp", ambiguous: true,
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.Timestamp++ }, wantErr: "timestamp"},
		{name: "nondeposit first transaction", ambiguous: true,
			mutate: func(batch *derivation.EspressoBatch) { batch.L1InfoDeposit = types.NewTx(&types.DynamicFeeTx{}) }, wantErr: "first transaction"},
		{name: "inconsistent epoch number",
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.EpochNum++ }, wantErr: "epoch"},
		{name: "inconsistent epoch hash",
			mutate: func(batch *derivation.EspressoBatch) { batch.Batch.EpochHash = common.Hash{0xff} }, wantErr: "epoch"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			batcher, _, status := newEspressoLoadingTestBatcher(t)
			batch, _ := newEspressoLoadingBatch(t, batcher, 12, status.LocalSafeL2.Hash)
			if scenario.ambiguous {
				batch.L1InfoDeposit = types.NewTx(&types.DepositTx{Data: []byte{0x01}})
			}
			if scenario.txs != nil {
				batch.Batch.Transactions = scenario.txs
			}
			if scenario.mutate != nil {
				scenario.mutate(batch)
			}

			decoded, err := batcher.unmarshalEspressoBatch(encodeSignedEspressoBatch(t, batch, key), 123)
			if scenario.wantErr != "" {
				require.ErrorContains(t, err, scenario.wantErr)
				require.Nil(t, decoded, "proven malformed data must not reach the SDK cache")
			} else {
				require.NoError(t, err)
				require.NotNil(t, decoded, "an unsupported format is not proof of invalidity")
				require.Equal(t, batch.Batch, decoded.Batch)
			}
		})
	}
}

// A malformed candidate must not occupy the cache key of a later eligible entry;
// real SDK polling then loads that entry and its child without skipping a height.
func TestEspressoStreamerRejectsMalformedBatchBeforeCaching(t *testing.T) {
	batcher, endpoints, status := newEspressoLoadingTestBatcher(t)
	_, block11 := newEspressoLoadingBatch(t, batcher, 11, status.LocalSafeL2.Hash)
	batch12, block12 := newEspressoLoadingBatch(t, batcher, 12, block11.Hash())
	batch13, block13 := newEspressoLoadingBatch(t, batcher, 13, block12.Hash())
	malformed12 := *batch12
	malformed12.Batch.Transactions = []hexutil.Bytes{{0x01}}
	require.Equal(t, batch12.Hash(), malformed12.Hash(), "the malformed and later eligible entries share the SDK cache key")

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	client := &stagedStreamerClient{heights: make(chan chan uint64)}
	for _, batch := range []*derivation.EspressoBatch{&malformed12, batch12, batch13} {
		client.payloads = append(client.payloads, espressoCommon.Transaction{
			Namespace: bigs.Uint64Strict(batcher.RollupConfig.L2ChainID), Payload: encodeSignedEspressoBatch(t, batch, key),
		})
	}
	batcher.Espresso.Client = client
	backend := newMockAuthBackend(t)
	backend.espressoBatcher = crypto.PubkeyToAddress(key.PublicKey)
	batcher.batchAuth = newTestBatchAuthenticator(t, backend)
	batcher.Espresso.LightClient, err = espressoLightClient.NewLightclientCaller(common.Address{2}, backend)
	require.NoError(t, err)
	origin := types.NewBlock(&types.Header{
		BaseFee: big.NewInt(10), Difficulty: common.Big0, Number: big.NewInt(100),
	}, nil, nil, trie.NewStackTrie(nil), types.DefaultBlockConfig).Header()
	require.Equal(t, batch12.Batch.EpochHash, origin.Hash())
	batcher.L1Client = &streamerValidationL1Client{fakeL1Client: &fakeL1Client{}, mockAuthBackend: backend, origin: origin}
	status.LocalSafeL2 = eth.L2BlockRef{Number: 11, Hash: block11.Hash(), L1Origin: batch12.L1Origin()}
	status.UnsafeL2 = eth.L2BlockRef{Number: 13, Hash: block13.Hash()}
	status.FinalizedL1 = eth.L1BlockRef{Number: genesisL1Origin, Hash: common.Hash{123}}
	endpoints.rollupClient.Mock.On("SyncStatus").Return(status, nil)
	endpoints.ethClient.Mock.On("PayloadByNumber", uint64(11)).Return(blockAsPayloadEnv(t, block11), new(error))

	ctx, cancel := context.WithCancel(t.Context())
	streamer, err := batcher.setupEspressoStreamer(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); streamer.Stop() })
	batcher.espressoSession = &espressoSession{streamer: streamer}
	require.NoError(t, streamer.Start(ctx))
	request := receiveTestValue(t, client.heights)
	request <- 1
	request = receiveTestValue(t, client.heights)
	require.Nil(t, streamer.Peek(ctx), "malformed block 12 must not enter the SDK cache")
	require.Equal(t, espressoLoadStop, batcher.espressoLoadBatch(ctx, status, 0))
	require.Empty(t, batcher.channelMgr.blocks)

	for i, block := range []*types.Block{block12, block13} {
		request <- uint64(i + 2)
		request = receiveTestValue(t, client.heights)
		require.Equal(t, espressoLoadAdded, batcher.espressoLoadBatch(ctx, status, 0), "each eligible entry must load its original L2 height")
		require.Equal(t, block.Hash(), batcher.channelMgr.tip)
	}
	require.Len(t, batcher.channelMgr.blocks, 2)
	require.Equal(t, block12.Hash(), batcher.channelMgr.blocks[0].Hash())
	require.Equal(t, block13.Hash(), batcher.channelMgr.blocks[1].Hash())
	require.Zero(t, batcher.espressoClearEpoch, "malformed input must not trigger resets")
	requireEspressoStreamerUnlocked(t, batcher)
}
