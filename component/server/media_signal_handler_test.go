package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/znasllc-io/memql/component/calls"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestMediaSignalHeartbeatFollowsOnlySuccessfulNativeChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := mediaSignalWriter{nextHeartbeat: time.Now().Add(mediaSignalHeartbeatInterval)}
		verified := 0
		check := func() error { verified++; return nil }
		time.Sleep(6 * time.Second)
		if _, err := w.forward(false, check); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		if wait, err := w.forward(true, check); err != nil || verified != 1 || wait != 6*time.Second {
			t.Fatalf("redundant heartbeat ran after a verified client frame: %d checks, wait %v, err %v", verified, wait, err)
		}
		denied := errors.New("admission closed")
		if _, err := w.forward(false, func() error { return denied }); err != denied {
			t.Fatalf("refused client frame returned %v", err)
		}
		time.Sleep(6 * time.Second)
		if wait, err := w.forward(true, check); err != nil || verified != 2 || wait != mediaSignalHeartbeatInterval {
			t.Fatalf("idle authority check missed its deadline: %d checks, wait %v, err %v", verified, wait, err)
		}
	})
}

func TestMediaSignalHeartbeatDeadlineFollowsCompletionAndRefusesFailedRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		w := mediaSignalWriter{nextHeartbeat: started.Add(mediaSignalHeartbeatInterval)}
		time.Sleep(6 * time.Second)
		if wait, err := w.forward(false, func() error { time.Sleep(4 * time.Second); return nil }); err != nil || wait != 8*time.Second || !w.nextHeartbeat.Equal(started.Add(18*time.Second)) {
			t.Fatalf("idle renewal was not based on successful completion: wait %v, err %v, next %v", wait, err, w.nextHeartbeat.Sub(started))
		}
		time.Sleep(8 * time.Second)
		before := w.nextHeartbeat
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := w.forward(true, func() error { <-ctx.Done(); return ctx.Err() }); !errors.Is(err, context.DeadlineExceeded) || w.nextHeartbeat != before {
			t.Fatalf("failed idle authority renewed the schedule: %v", err)
		}
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		if _, err := w.forward(false, func() error { return ctx.Err() }); !errors.Is(err, context.Canceled) || w.nextHeartbeat != before {
			t.Fatalf("cancelled client frame renewed the schedule: %v", err)
		}
	})
}

type signalServiceFunc func(context.Context, string) (*calls.MediaSignalAdmission, error)

func (f signalServiceFunc) BeginMediaSignal(ctx context.Context, token string) (*calls.MediaSignalAdmission, error) {
	return f(ctx, token)
}

func (f signalServiceFunc) CheckMediaSignal(ctx context.Context, token string) error {
	_, err := f(ctx, token)
	return err
}

type signalReadOnlyCheck struct {
	signalServiceFunc
	check func(context.Context, string) error
}

func (f signalReadOnlyCheck) CheckMediaSignal(ctx context.Context, token string) error {
	return f.check(ctx, token)
}

func signalJoin(t *testing.T, json bool) (int, []byte) {
	t.Helper()
	response := &livekit.SignalResponse{Message: &livekit.SignalResponse_Join{Join: &livekit.JoinResponse{Room: &livekit.Room{Name: "native-room"}, Participant: &livekit.ParticipantInfo{Identity: "native-identity"}}}}
	if json {
		bytes, err := protojson.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		return websocket.TextMessage, bytes
	}
	bytes, err := proto.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	return websocket.BinaryMessage, bytes
}

func signalAdmission(upstream string) *calls.MediaSignalAdmission {
	return &calls.MediaSignalAdmission{UpstreamURL: upstream, UpstreamToken: "native-upstream", UpstreamGuard: "native-guard", Room: "native-room", Identity: "native-identity", ExpiresAt: time.Now().Add(time.Second), Forward: func(ctx context.Context, run func(context.Context) error) error { return run(ctx) }, Confirm: func(context.Context) error { return nil }, Close: func(context.Context, bool) error { return nil }}
}

func TestMediaSignalRefusesUncredentialedAndUnknownRoutesUnread(t *testing.T) {
	var begins atomic.Int32
	h := NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) {
		begins.Add(1)
		return nil, errors.New("denied")
	}))
	for _, path := range []string{"/media/rtc", "/media/rtc/validate", "/media/rtc/v1", "/media/rtc/v1/validate", "/media/rtc/extra?access_token=x", "/media/rtc/validate?access_token=a&access_token=b"} {
		r := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatalf("%s returned %d", path, w.Code)
		}
	}
	streamed := httptest.NewRequest("GET", "/media/rtc/validate?access_token=issued", nil)
	streamed.ContentLength = -1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, streamed)
	if w.Code != 404 {
		t.Fatal("streamed GET body accepted")
	}
	if begins.Load() != 0 {
		t.Fatal("refusal reached native service")
	}
}

func TestMediaSignalValidationNeverBeginsOrRetiresConnection(t *testing.T) {
	for _, path := range []string{"/media/rtc/validate", "/media/rtc/v1/validate"} {
		t.Run(path, func(t *testing.T) {
			var checked atomic.Bool
			h := NewMediaSignalHandler(signalReadOnlyCheck{
				signalServiceFunc: func(context.Context, string) (*calls.MediaSignalAdmission, error) {
					t.Error("validation began a participant admission")
					return nil, errors.New("unexpected join")
				},
				check: func(_ context.Context, token string) error {
					if token != "issued" {
						t.Error("wrong validation credential")
					}
					checked.Store(true)
					return nil
				},
			})
			r := httptest.NewRequest("GET", path+"?access_token=issued&publish=other&url=http://untrusted.invalid", nil)
			r.Header.Set(mediaSignalGuardHeader, "caller-guard")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != "success" || !checked.Load() {
				t.Fatalf("validation failed: %d, checked %v", w.Code, checked.Load())
			}
		})
	}
}

func TestMediaSignalBuffersBothProtocolsUntilNativeConfirmation(t *testing.T) {
	for _, path := range []string{"/media/rtc", "/media/rtc/v1"} {
		for _, json := range []bool{false, true} {
			t.Run(path+map[bool]string{true: "/json", false: "/protobuf"}[json], func(t *testing.T) {
				kind, first := signalJoin(t, json)
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != strings.TrimPrefix(path, "/media") || r.Header.Get("Authorization") != "Bearer native-upstream" || r.Header.Get(mediaSignalGuardHeader) != "native-guard" || r.URL.Query().Has("access_token") || r.URL.Query().Has("publish") {
						t.Error("request escaped fixed native destination/token/guard")
					}
					conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					conn.WriteMessage(kind, first)
					conn.ReadMessage()
				}))
				defer provider.Close()
				a := signalAdmission(provider.URL)
				var confirmed atomic.Bool
				a.Confirm = func(context.Context) error { confirmed.Store(true); return errors.New("authority revoked") }
				h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
				defer h.Close()
				conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+path+"?access_token=issued", nil)
				if conn != nil {
					conn.Close()
					t.Fatal("unconfirmed provider response escaped")
				}
				if err == nil || response == nil || response.StatusCode != 404 || !confirmed.Load() {
					t.Fatal("failed to fence native confirmation")
				}
				response.Body.Close()
			})
		}
	}
}

func TestMediaSignalRechecksEveryClientFrame(t *testing.T) {
	kind, first := signalJoin(t, false)
	providerFrames := make(chan int, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.WriteMessage(kind, first)
		_, _, err = conn.ReadMessage()
		if err == nil {
			providerFrames <- 1
		} else {
			providerFrames <- 0
		}
	}))
	defer provider.Close()
	a := signalAdmission(provider.URL)
	var count atomic.Int32
	a.Forward = func(ctx context.Context, run func(context.Context) error) error {
		if count.Add(1) > 1 {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 5*time.Second {
				t.Error("client frame escaped the existing five-second admission bound")
			}
			return errors.New("revoked")
		}
		return run(ctx)
	}
	h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
	defer h.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err = conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	request, _ := proto.Marshal(&livekit.SignalRequest{Message: &livekit.SignalRequest_Ping{Ping: 1}})
	conn.WriteMessage(websocket.BinaryMessage, request)
	select {
	case received := <-providerFrames:
		if received != 0 {
			t.Fatal("revoked frame forwarded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revoked connection not closed")
	}
}

func TestMediaSignalAmbiguousHandshakeRemainsPending(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			conn.Close()
		}
	}))
	defer provider.Close()
	closed := make(chan bool, 1)
	a := signalAdmission(provider.URL)
	a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
	h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
	defer h.Close()
	_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued", nil)
	if err == nil {
		t.Fatal("ambiguous handshake accepted")
	}
	if response != nil {
		response.Body.Close()
	}
	select {
	case definitive := <-closed:
		if definitive {
			t.Fatal("EOF after upstream dial settled pending intent")
		}
	case <-time.After(time.Second):
		t.Fatal("admission not closed")
	}
}

func TestMediaSignalReconnectAndInitialIdentity(t *testing.T) {
	data, _ := proto.Marshal(&livekit.SignalResponse{Message: &livekit.SignalResponse_Reconnect{Reconnect: &livekit.ReconnectResponse{}}})
	if !mediaSignalInitial(websocket.BinaryMessage, data, "r", "i") {
		t.Fatal("reconnect unsupported")
	}
	kind, data := signalJoin(t, false)
	if mediaSignalInitial(kind, data, "other-room", "native-identity") || mediaSignalInitial(kind, data, "native-room", "other-identity") {
		t.Fatal("provider identity mismatch accepted")
	}
}

func TestMediaSignalProviderLeaveSettlesRefusedHandshake(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		bytes, _ := proto.Marshal(&livekit.SignalResponse{Message: &livekit.SignalResponse_Leave{Leave: &livekit.LeaveRequest{}}})
		_ = conn.WriteMessage(websocket.BinaryMessage, bytes)
	}))
	defer provider.Close()
	closed := make(chan bool, 1)
	a := signalAdmission(provider.URL)
	a.Confirm = func(context.Context) error { t.Error("provider refusal confirmed"); return nil }
	a.Close = func(_ context.Context, definitive bool) error { closed <- definitive; return nil }
	h := httptest.NewServer(NewMediaSignalHandler(signalServiceFunc(func(context.Context, string) (*calls.MediaSignalAdmission, error) { return a, nil })))
	defer h.Close()
	_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.URL, "http")+"/media/rtc?access_token=issued", nil)
	if err == nil {
		t.Fatal("provider refusal accepted")
	}
	if response != nil {
		response.Body.Close()
	}
	select {
	case definitive := <-closed:
		if !definitive {
			t.Fatal("definitive provider refusal remained uncertain")
		}
	case <-time.After(time.Second):
		t.Fatal("refused admission not closed")
	}
}
