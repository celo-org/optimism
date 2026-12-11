package conductor

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
)

// TestRPCServerAppliesHTTPBodyLimit checks that the conductor hands HTTPBodyLimitMB to its RPC
// server. Without it, op-node's commits of blocks over 5 MiB of JSON get a 413 and stall the chain.
func TestRPCServerAppliesHTTPBodyLimit(t *testing.T) {
	cfg := mockConfig(t)
	cfg.RPC.ListenAddr = "127.0.0.1"
	cfg.HTTPBodyLimitMB = 64
	oc := &OpConductor{cfg: &cfg, log: testlog.Logger(t, log.LevelInfo), version: "test"}
	require.NoError(t, oc.initRPCServer(t.Context()))
	require.NoError(t, oc.rpcServer.Start())
	t.Cleanup(func() { require.NoError(t, oc.rpcServer.Stop()) })

	client, err := rpc.Dial(oc.HTTPEndpoint())
	require.NoError(t, err)
	t.Cleanup(client.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// conductor_leader takes no arguments, so a ~6 MiB argument that passes the body limit comes
	// back as a JSON-RPC argument error instead of an HTTP 413.
	err = client.CallContext(ctx, nil, "conductor_leader", make(hexutil.Bytes, 3*1024*1024))
	require.ErrorContains(t, err, "too many arguments")
}
