package worker

import (
	"context"
	"strconv"
	"sync"
	"testing"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"

	"github.com/znasllc-io/memql/component/auth"
)

// standingRecorder is fakeRecorder that also notes who the caller of each
// write is and where they stand. The recorder the engine wires
// (integrations/work, SessionWriter) borrows the owner's actor from the
// context it is handed and writes each row in that actor's Work destination,
// so the context the runner hands over is what places a session's recording.
type standingRecorder struct {
	*fakeRecorder
	mu    sync.Mutex
	stood map[string][]string
}

func (s *standingRecorder) note(ctx context.Context, write string) {
	who := "nobody"
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		who = ac.UserId + " in " + strconv.Quote(ac.WorkScope)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stood == nil {
		s.stood = map[string][]string{}
	}
	s.stood[write] = append(s.stood[write], who)
}

func (s *standingRecorder) OpenRecording(ctx context.Context, r RecordingOpen) (string, error) {
	s.note(ctx, "open")
	return s.fakeRecorder.OpenRecording(ctx, r)
}

func (s *standingRecorder) RecordAction(ctx context.Context, r RecordedAction) error {
	s.note(ctx, "action")
	return s.fakeRecorder.RecordAction(ctx, r)
}

func (s *standingRecorder) RecordGap(ctx context.Context, r RecordedGap) error {
	s.note(ctx, "gap")
	return s.fakeRecorder.RecordGap(ctx, r)
}

func (s *standingRecorder) CloseRecording(ctx context.Context, r RecordingClose) error {
	s.note(ctx, "close")
	return s.fakeRecorder.CloseRecording(ctx, r)
}

func (s *standingRecorder) HeartbeatRecording(ctx context.Context, r RecordingHeartbeat) error {
	s.note(ctx, "heartbeat")
	return s.fakeRecorder.HeartbeatRecording(ctx, r)
}

func (s *standingRecorder) writes() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]string{}
	for write, who := range s.stood {
		out[write] = append([]string(nil), who...)
	}
	return out
}

// A SESSION'S RECORDING IS WRITTEN WHERE THE CALL ACTS. The runner opens the
// recording, records each action and closes it under the context of the call
// that ran the session, so the caller's actor, and with it the Work
// destination, reaches every write. A recording opened or closed under a
// context of the runner's own would be filed in MemQL OS whatever the caller
// was doing, and a deployable's history would not show the turn it asked for.
func TestASessionsRecordingIsWrittenUnderTheCallersActor(t *testing.T) {
	for _, destination := range []string{"site:canvas:production", "site:canvas:sandbox", ""} {
		t.Run(strconv.Quote(destination), func(t *testing.T) {
			runner, session, _, fake, _ := recordingFixture(t)
			rec := &standingRecorder{fakeRecorder: fake}
			runner.Recorder = rec
			spec := runSpec()

			caller := auth.ContextWithUserActor(context.Background(), spec.OwnerUserId)
			standing, _ := auth.AccessFromContext(caller)
			there := *standing
			there.WorkScope = destination
			caller = auth.ContextWithAccessAsGiven(caller, &there)
			want := there.UserId + " in " + strconv.Quote(destination)

			go func() {
				waitForSession(t, session, spec.SessionId)
				session.handleAppSessionChunk(actionChunk(t, 1, map[string]any{
					"id": "toolu_1", "seq": 1, "tool": "exec", "args": map[string]any{"command": "ls"},
				}))
				session.handleAppSessionEnd(&memqlv1.AppSessionEnd{SessionId: spec.SessionId})
			}()
			if _, err := runner.Run(caller, session.worker, spec, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}

			stood := rec.writes()
			for _, write := range []string{"open", "action", "close"} {
				if len(stood[write]) == 0 {
					t.Fatalf("the session wrote no %q; the test would prove nothing about it: %v", write, stood)
				}
			}
			for write, callers := range stood {
				for _, who := range callers {
					if who != want {
						t.Errorf("the recording's %s was written by %s, want %s: the write is filed where its caller stands", write, who, want)
					}
				}
			}
		})
	}
}
