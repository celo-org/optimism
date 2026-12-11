package rpc

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum-optimism/optimism/op-service/testlog"
)

type payloadSizeAPI struct{}

func (payloadSizeAPI) Size(data hexutil.Bytes) int {
	return len(data)
}

// TestHTTPBodyLimit sends a JSON-RPC request larger than go-ethereum's 5 MiB default body limit,
// the size op-node's conductor_commitUnsafePayload reaches for a block with ~2.6 MB of tx data.
func TestHTTPBodyLimit(t *testing.T) {
	// Hex encoding doubles the payload, so the request body is a little over 6 MiB.
	payload := make(hexutil.Bytes, 3*1024*1024)

	startServer := func(t *testing.T, opts ...Option) string {
		server := ServerFromConfig(&ServerConfig{
			RpcOptions: append([]Option{WithLogger(testlog.Logger(t, log.LevelInfo))}, opts...),
			Host:       "127.0.0.1",
			Port:       0,
			AppVersion: "test",
		})
		server.AddAPI(rpc.API{Namespace: "payload", Service: payloadSizeAPI{}})
		require.NoError(t, server.Start())
		t.Cleanup(func() { require.NoError(t, server.Stop()) })
		return "http://" + server.Endpoint()
	}
	callSize := func(t *testing.T, endpoint string) (int, error) {
		client, err := rpc.Dial(endpoint)
		require.NoError(t, err)
		t.Cleanup(client.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var size int
		err = client.CallContext(ctx, &size, "payload_size", payload)
		return size, err
	}

	t.Run("default limit rejects the request", func(t *testing.T) {
		_, err := callSize(t, startServer(t))
		var httpErr rpc.HTTPError
		require.True(t, errors.As(err, &httpErr), "expected an HTTP error, got %v", err)
		require.Equal(t, http.StatusRequestEntityTooLarge, httpErr.StatusCode)
	})

	t.Run("raised limit accepts the request", func(t *testing.T) {
		size, err := callSize(t, startServer(t, WithHTTPBodyLimit(64*1024*1024)))
		require.NoError(t, err)
		require.Equal(t, len(payload), size)
	})
}
