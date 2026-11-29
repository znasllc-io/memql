package memql

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
)

// A query that ended because its caller went away is not an engine failure:
// "memql query execution failed: context canceled" was an ERROR on the bff
// for every closed tab (3 in the 2026-11-29 window). The decision reads the
// caller's context, never the error string.
func TestCallerGoneCode(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()

	if code, ok := callerGoneCode(cancelled); !ok || code != codes.Canceled {
		t.Errorf("cancelled caller: %v %v, want Canceled", code, ok)
	}
	if code, ok := callerGoneCode(expired); !ok || code != codes.DeadlineExceeded {
		t.Errorf("expired caller: %v %v, want DeadlineExceeded", code, ok)
	}
	// THE CONTROL: a live caller whose query the ENGINE cancelled (its own
	// timeout, a shutdown) is still an internal failure to report.
	if _, ok := callerGoneCode(context.Background()); ok {
		t.Error("a live caller must not be read as gone, whatever the error says")
	}
}
