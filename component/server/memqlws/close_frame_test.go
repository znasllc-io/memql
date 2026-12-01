package memqlws

import (
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"nhooyr.io/websocket"
)

func TestAnAccountSwitchedStreamClosesTheSocketWithItsReason(t *testing.T) {
	code, reason := closeFrameFor(status.Error(codes.Aborted, "account_switched"))
	if code != StatusAccountSwitched || reason != "account_switched" {
		t.Fatalf("got %d %q", code, reason)
	}
	for _, err := range []error{nil, errors.New("x"), status.Error(codes.Unauthenticated, "account_switched"), status.Error(codes.Aborted, "other")} {
		if code, reason := closeFrameFor(err); code != websocket.StatusNormalClosure || reason != "" {
			t.Fatalf("%v: got %d %q", err, code, reason)
		}
	}
}
