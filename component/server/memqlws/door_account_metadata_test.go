package memqlws

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/frontdoor"
)

// The door the edge stamped on the upgrade request reaches the stream as
// metadata, beside the credential whichever channel carried it. The stream's
// server decides whether to believe it (component/grpc session_account_stream.go).
func TestTheDoorAccountRidesTheStreamAsMetadata(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
	r.Header.Set("Authorization", "Bearer abc")
	r.Header.Set(frontdoor.DoorAccountHeader, "client")
	md := metadataFromRequest(r)
	require.Equal(t, []string{"client"}, md.Get("x-memql-door-account"))
	require.Equal(t, []string{"example.com"}, md.Get("x-memql-request-host"))
	require.Equal(t, []string{"Bearer abc"}, md.Get("authorization"))

	r = httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "bearer, sub-token")
	r.Header.Set(frontdoor.DoorAccountHeader, "client")
	md = metadataFromRequest(r)
	require.Equal(t, []string{"client"}, md.Get("x-memql-door-account"))
	require.Equal(t, []string{"example.com"}, md.Get("x-memql-request-host"))

	r = httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
	missing := metadataFromRequest(r)
	require.Empty(t, missing.Get("x-memql-door-account"))
	require.Equal(t, []string{"example.com"}, missing.Get("x-memql-request-host"))
}
