package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/znasllc-io/memql/component/calls"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func signalRecoveryFrame(t *testing.T, kind int, response *livekit.SignalResponse) []byte {
	t.Helper()
	var data []byte
	var err error
	if kind == websocket.TextMessage {
		data, err = protojson.Marshal(response)
	} else {
		data, err = proto.Marshal(response)
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func signalRestartLeave() *livekit.LeaveRequest {
	return &livekit.LeaveRequest{Reason: livekit.DisconnectReason_STATE_MISMATCH, Action: livekit.LeaveRequest_RECONNECT}
}

func signalResumeQuery(t *testing.T, path string) string {
	t.Helper()
	if path == "/media/rtc" {
		return "&reconnect=1&sid=PA_old"
	}
	join, err := proto.Marshal(&livekit.JoinRequest{Reconnect: true, ParticipantSid: "PA_old"})
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := proto.Marshal(&livekit.WrappedJoinRequest{JoinRequest: join})
	if err != nil {
		t.Fatal(err)
	}
	return "&" + url.Values{"join_request": {base64.URLEncoding.EncodeToString(wrapped)}}.Encode()
}

func TestMediaSignalRestartCannotBypassNativeBegin(t *testing.T) {
	for _, path := range []string{"/media/rtc", "/media/rtc/v1"} {
		t.Run(path, func(t *testing.T) {
			var begins atomic.Int32
			h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(_ context.Context, token string) (*calls.MediaSignalAdmission, error) {
				begins.Add(1)
				if token != "issued" {
					t.Error("native admission did not receive the issued token")
				}
				return nil, errors.New("current native grant denied")
			})))
			defer h.Close()
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+path+"?access_token=issued"+signalResumeQuery(t, path), nil)
			if conn != nil {
				conn.Close()
				t.Fatal("resume bypassed fresh native admission")
			}
			if err == nil || response == nil || response.StatusCode != 404 || begins.Load() != 1 {
				t.Fatal("native Begin refusal was replaced with recovery authority")
			}
			response.Body.Close()
		})
	}
}

// Pinned LiveKit sends this refusal when native cleanup has removed the old
// participant. The SDK needs the typed Leave to stop resuming that old SID and
// make a full join. Neither refusal delivery nor a subsequent join may borrow
// confirmation or authority from the previous connection.
func TestMediaSignalStateMismatchAllowsFreshJoinAfterRefusedResume(t *testing.T) {
	for _, path := range []string{"/media/rtc", "/media/rtc/v1"} {
		for _, kind := range []int{websocket.BinaryMessage, websocket.TextMessage} {
			for _, legacy := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/kind%d/legacy%t", path, kind, legacy), func(t *testing.T) {
					leave := signalRestartLeave()
					leave.Regions = &livekit.RegionSettings{Regions: []*livekit.RegionInfo{{Url: "https://untrusted.invalid", Region: "PRIVATE"}}}
					if legacy {
						leave.Action, leave.CanReconnect = livekit.LeaveRequest_DISCONNECT, true
					}
					refused := signalRecoveryFrame(t, kind, &livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: leave}})
					_, joined := signalJoin(t, kind == websocket.TextMessage)
					var providerJoins, providerResumes, begins, forwards, confirms atomic.Int32
					provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							return
						}
						defer conn.Close()
						if r.URL.Query().Get("reconnect") == "1" || r.URL.Query().Has("join_request") {
							providerResumes.Add(1)
							_ = conn.WriteMessage(kind, refused)
						} else {
							providerJoins.Add(1)
							_ = conn.WriteMessage(kind, joined)
						}
						_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
						if _, _, err := conn.ReadMessage(); err == nil {
							t.Error("refusal or fresh join forwarded an unexpected client frame")
						}
					}))
					defer provider.Close()
					closed := make(chan bool, 2)
					h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) {
						begins.Add(1)
						a := signalAdmission(provider.URL)
						a.Forward = func(ctx context.Context, run func(context.Context) error) error { forwards.Add(1); return run(ctx) }
						a.Confirm = func(context.Context) error { confirms.Add(1); return nil }
						a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
						return a, nil
					})))
					defer h.Close()
					base := "ws" + strings.TrimPrefix(h.URL, "http") + path + "?access_token=issued"
					conn, response, err := websocket.DefaultDialer.Dial(base+signalResumeQuery(t, path), nil)
					if err != nil {
						if response != nil {
							response.Body.Close()
						}
						t.Fatal("definitive resume refusal was hidden as a transport failure")
					}
					defer conn.Close()
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					gotKind, data, err := conn.ReadMessage()
					var got livekit.SignalResponse
					if err != nil || gotKind != kind || mediaSignalDecode(gotKind, data, &got) != nil || !proto.Equal(&got, &livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: signalRestartLeave()}}) {
						t.Fatal("recovery was not the exact sanitized Leave")
					}
					if _, _, err := conn.ReadMessage(); err == nil {
						t.Fatal("recovery response entered an ongoing relay")
					}
					select {
					case definitive := <-closed:
						if !definitive {
							t.Fatal("provider refusal lost its definitive cleanup")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("refused connection not retired")
					}
					if confirms.Load() != 0 || forwards.Load() != 2 {
						t.Fatal("recovery bypassed fresh authority or confirmed refused media")
					}
					fresh, _, err := websocket.DefaultDialer.Dial(base, nil)
					if err != nil {
						t.Fatal("fresh join failed after definitive refusal")
					}
					defer fresh.Close()
					_ = fresh.SetReadDeadline(time.Now().Add(2 * time.Second))
					gotKind, data, err = fresh.ReadMessage()
					if err != nil || mediaSignalDecode(gotKind, data, &got) != nil || got.GetJoin() == nil || confirms.Load() != 1 || begins.Load() != 2 || providerJoins.Load() != 1 || providerResumes.Load() != 1 {
						t.Fatal("full join did not take independent native admission and confirmation")
					}
				})
			}
		}
	}
}

func TestMediaSignalRestartRequiresFreshAuthority(t *testing.T) {
	for _, failure := range []string{"revoked", "cancelled", "deadline"} {
		t.Run(failure, func(t *testing.T) {
			data := signalRecoveryFrame(t, websocket.BinaryMessage, &livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: signalRestartLeave()}})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err == nil {
					defer conn.Close()
					_ = conn.WriteMessage(websocket.BinaryMessage, data)
				}
			}))
			defer provider.Close()
			a := signalAdmission(provider.URL)
			var forwards atomic.Int32
			a.Forward = func(ctx context.Context, run func(context.Context) error) error {
				if forwards.Add(1) == 1 {
					return run(ctx)
				}
				if failure == "cancelled" {
					stopped, cancel := context.WithCancel(ctx)
					cancel()
					return run(stopped)
				}
				if failure == "deadline" {
					stopped, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer cancel()
					return run(stopped)
				}
				return errors.New("native authority revoked")
			}
			a.Confirm = func(context.Context) error { t.Error("refusal confirmed"); return nil }
			closed := make(chan bool, 1)
			a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
			h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
			defer h.Close()
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued&reconnect=1&sid=PA_old", nil)
			if conn != nil {
				conn.Close()
				t.Fatal("revoked/cancelled authority released a recovery frame")
			}
			if err == nil || response == nil || response.StatusCode != 404 || forwards.Load() != 2 {
				t.Fatal("fresh recovery authority was not required")
			}
			response.Body.Close()
			select {
			case definitive := <-closed:
				if !definitive {
					t.Fatal("revocation lost definitive provider refusal")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("revoked recovery did not clean up")
			}
		})
	}
}

func TestMediaSignalRestartDoesNotTunnelOtherProviderFrames(t *testing.T) {
	cases := map[string]*livekit.SignalResponse{
		"malformed":      nil,
		"ordinary_leave": {Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{}}},
		"other_reason":   {Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{Reason: livekit.DisconnectReason_PARTICIPANT_REMOVED, Action: livekit.LeaveRequest_RECONNECT}}},
		"resume_only":    {Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{Reason: livekit.DisconnectReason_STATE_MISMATCH, Action: livekit.LeaveRequest_RESUME}}},
		"unknown_action": {Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{Reason: livekit.DisconnectReason_STATE_MISMATCH, Action: livekit.LeaveRequest_Action(100), CanReconnect: true}}},
		"other_frame":    {Message: &livekit.SignalResponse_Pong{Pong: 42}},
		"wrong_identity": {Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{Room: &livekit.Room{Name: "native-room"}, Participant: &livekit.ParticipantInfo{Identity: "other"}}}},
	}
	for name, frame := range cases {
		t.Run(name, func(t *testing.T) {
			data := []byte{0xff}
			if frame != nil {
				data = signalRecoveryFrame(t, websocket.BinaryMessage, frame)
			}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err == nil {
					defer conn.Close()
					_ = conn.WriteMessage(websocket.BinaryMessage, data)
				}
			}))
			defer provider.Close()
			a := signalAdmission(provider.URL)
			var forwards atomic.Int32
			a.Forward = func(ctx context.Context, run func(context.Context) error) error { forwards.Add(1); return run(ctx) }
			a.Confirm = func(context.Context) error { t.Error("unrecognized response confirmed"); return nil }
			closed := make(chan bool, 1)
			a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
			h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
			defer h.Close()
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued&reconnect=1&sid=PA_old", nil)
			if conn != nil {
				conn.Close()
				t.Fatal("unrecognized provider frame escaped")
			}
			if err == nil || response == nil || response.StatusCode != 404 || forwards.Load() != 1 {
				t.Fatal("unrecognized response changed refusal path")
			}
			response.Body.Close()
			select {
			case definitive := <-closed:
				if definitive != (frame.GetLeave() != nil) {
					t.Fatal("unexpected response changed definitive/uncertain cleanup")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("unexpected response did not retain cleanup outcome")
			}
		})
	}
}

type signalBlockedUpgrade struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w signalBlockedUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestMediaSignalRestartUpgradeHonorsAuthorityDeadline(t *testing.T) {
	data := signalRecoveryFrame(t, websocket.BinaryMessage, &livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: signalRestartLeave()}})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			defer conn.Close()
			_ = conn.WriteMessage(websocket.BinaryMessage, data)
		}
	}))
	defer provider.Close()
	a := signalAdmission(provider.URL)
	var forwards, upgradeFailures, initialWrites atomic.Int32
	a.Forward = func(ctx context.Context, run func(context.Context) error) error {
		if forwards.Add(1) == 1 {
			return run(ctx)
		}
		bounded, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
		defer cancel()
		return run(bounded)
	}
	a.Confirm = func(context.Context) error { t.Error("timed out recovery confirmed media"); return nil }
	a.Observe = func(phase string, _ time.Duration, err error) {
		if phase == "downstream_upgrade" && err != nil {
			upgradeFailures.Add(1)
		}
		if phase == "downstream_initial" {
			initialWrites.Add(1)
		}
	}
	closed := make(chan bool, 1)
	a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
	serverSide, unreadPeer := net.Pipe()
	defer serverSide.Close()
	defer unreadPeer.Close()
	r := httptest.NewRequest("GET", "/media/rtc?access_token=issued&reconnect=1&sid=PA_old", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	var challenge [16]byte
	if _, err := rand.Read(challenge[:]); err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(challenge[:]))
	h := NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil }))
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(signalBlockedUpgrade{httptest.NewRecorder(), serverSide}, r) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		unreadPeer.Close()
		<-done
		t.Fatal("upgrade held native authority beyond its carried deadline")
	}
	if forwards.Load() != 2 || upgradeFailures.Load() != 1 || initialWrites.Load() != 0 {
		t.Fatal("blocked handshake did not fail before frame delivery")
	}
	select {
	case definitive := <-closed:
		if !definitive {
			t.Fatal("write timeout lost definitive provider refusal")
		}
	default:
		t.Fatal("timed out upgrade omitted native cleanup")
	}
}

func TestMediaSignalRestartRequiresCarriedResumeSID(t *testing.T) {
	for _, query := range []string{"", "&sid=PA_old", "&reconnect=1", "&reconnect=1&sid=", "&reconnect=1&sid=wrong", "&reconnect=1&sid=PA_bad%20sid", "&reconnect=1&reconnect=0&sid=PA_old", "&reconnect=1&sid=PA_old&sid=PA_other"} {
		t.Run(query, func(t *testing.T) {
			data := signalRecoveryFrame(t, websocket.BinaryMessage, &livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: signalRestartLeave()}})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err == nil {
					defer conn.Close()
					_ = conn.WriteMessage(websocket.BinaryMessage, data)
				}
			}))
			defer provider.Close()
			a := signalAdmission(provider.URL)
			var forwards atomic.Int32
			a.Forward = func(ctx context.Context, run func(context.Context) error) error { forwards.Add(1); return run(ctx) }
			a.Confirm = func(context.Context) error { t.Error("ordinary join refusal confirmed"); return nil }
			h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
			defer h.Close()
			conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued"+query, nil)
			if conn != nil {
				conn.Close()
				t.Fatal("non-resume request released recovery")
			}
			if err == nil || response == nil || response.StatusCode != 404 || forwards.Load() != 1 {
				t.Fatal("ordinary join refusal path changed")
			}
			response.Body.Close()
		})
	}
}
