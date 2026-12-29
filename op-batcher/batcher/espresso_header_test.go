package batcher

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	espressoClient "github.com/EspressoSystems/espresso-network/sdks/go/client"
	"github.com/stretchr/testify/require"
)

// decafHeaderV07 is the first 0.7 header on Decaf. Unlike earlier versions, it has
// no builder_commitment field.
//
//go:embed testdata/decaf_header_27770976.json
var decafHeaderV07 string

// The streamer fetches the header of every HotShot block it reads and never moves past
// a range it cannot parse, so an SDK that rejects the network's header version stops
// the batcher from posting to L1.
func TestEspressoClientReadsV07Headers(t *testing.T) {
	const height = 27770976
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "[%s]", decafHeaderV07)
	}))
	defer srv.Close()

	client, err := espressoClient.NewClientFromOptions(
		espressoClient.WithBaseUrl(srv.URL),
		espressoClient.WithTransactionSubmitter(espressoClient.NewQuerySubmitter(srv.URL)),
	)
	require.NoError(t, err)

	headers, err := client.FetchHeadersByRange(context.Background(), height, height+1)
	require.NoError(t, err)
	require.Len(t, headers, 1)
	require.Equal(t, uint64(height), headers[0].Header.GetBlockHeight())
	require.NotNil(t, headers[0].Header.GetL1Finalized())
	require.Equal(t, uint64(12349878), headers[0].Header.GetL1Finalized().Number)
}
