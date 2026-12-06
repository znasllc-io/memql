package memqlws

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"nhooyr.io/websocket"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/core/clientaddr"
)

// THE BRIDGE VOUCHES FOR THE ADDRESS ITS REQUEST CAME FROM (2026-12-06).
//
// The bridge opens its stream to this process's own gRPC listener, so the
// stream's peer is loopback for every browser, and an admin action taken in
// MemQL OS named no address on its audit record. The bridge now hands the
// stream the address its HTTP request came from: the right-most
// X-Forwarded-For entry (the ingress's, or the edge's since
// TestTheBFFHearsTheVisitor), else the peer. It goes under its own key with
// this process's key in it (core/clientaddr), never as x-forwarded-for, which
// the stream records on every row a person writes.
func TestTheBridgeVouchesForTheAddressItsRequestCameFrom(t *testing.T) {
	const visitor = "203.0.113.7"

	// streamOpenedWith dials the bridge with headers and returns the metadata
	// the stream it opened carried.
	streamOpenedWith := func(t *testing.T, headers http.Header) metadata.MD {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		grpcServer := grpc.NewServer()
		svc := &stubMemqlService{}
		memqlv1.RegisterMemqlServiceServer(grpcServer, svc)
		go func() { _ = grpcServer.Serve(lis) }()
		t.Cleanup(grpcServer.Stop)

		bridge, err := New(Options{
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
			Endpoint: lis.Addr().String(),
		})
		require.NoError(t, err)
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := auth.ContextWithClaims(r.Context(), map[string]any{"role": "admin", "sub": "tester"})
			bridge.ServeHTTP(w, r.WithContext(ctx))
		}))
		t.Cleanup(app.Close)

		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(app.URL, "http")+"/memql/ws",
			&websocket.DialOptions{HTTPHeader: headers})
		require.NoError(t, err)
		defer conn.Close(websocket.StatusNormalClosure, "done")

		require.Eventually(t, func() bool {
			svc.mu.Lock()
			defer svc.mu.Unlock()
			return svc.md != nil
		}, 2*time.Second, 10*time.Millisecond, "the bridge opened no stream")
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.md
	}
	vouchedFor := func(t *testing.T, md metadata.MD) string {
		t.Helper()
		addr, ok := clientaddr.Vouched(md.Get(clientaddr.VouchKey))
		require.True(t, ok, "the stream carries no vouch this process accepts: %q", md.Get(clientaddr.VouchKey))
		return addr.String()
	}

	t.Run("the address the hop in front wrote", func(t *testing.T) {
		md := streamOpenedWith(t, http.Header{"X-Forwarded-For": {"192.0.2.1, " + visitor}})
		require.Equal(t, visitor, vouchedFor(t, md))
	})
	t.Run("with no header, the peer", func(t *testing.T) {
		md := streamOpenedWith(t, nil)
		require.Equal(t, "127.0.0.1", vouchedFor(t, md))
	})
	t.Run("a caller's own vouch never reaches the stream", func(t *testing.T) {
		// The bridge builds the stream's metadata itself, so a header a
		// caller writes under the same name is not passed on, and the one
		// value the stream carries vouches for the visitor.
		md := streamOpenedWith(t, http.Header{
			"X-Forwarded-For":        {visitor},
			"X-Memql-Client-Address": {"forged 192.0.2.66"},
		})
		require.Len(t, md.Get(clientaddr.VouchKey), 1)
		require.Equal(t, visitor, vouchedFor(t, md))
	})
	t.Run("nor x-forwarded-for, which the stream records on rows", func(t *testing.T) {
		md := streamOpenedWith(t, http.Header{"X-Forwarded-For": {visitor}})
		require.Empty(t, md.Get("x-forwarded-for"))
	})
}
