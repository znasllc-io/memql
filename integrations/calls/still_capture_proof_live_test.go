package calls

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gorilla/websocket"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/ivfwriter"
	"golang.org/x/image/draw"
	"golang.org/x/image/vp8"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/server"
)

// still_capture_proof_live_test.go -- A PROOF FOR A DESIGN RECORD, NOT A SHIPPED PATH.
//
// The Callkey design record "An owner's agent watches a camera and reports"
// (memql-callkey docs/design/2026-12-01-agent-camera-watch.md, section 4) proposes that
// the engine make a still picture itself: join the call's media room as a hidden
// participant that may only receive, subscribe to the live source's video track and
// nothing else, take the next VP8 key frame, decode it in memory, encode a JPEG and
// leave. The owner approved that "after a local proof". This file is that proof and
// nothing more. It adds no agent tool, permission, schema or production code path, and
// the rule in media.go that media never passes through MemQL is unchanged by it. Its
// result is in memql-callkey docs/evidence/2026-12-01-still-capture-spike.json.
//
// WHAT IT RUNS AGAINST. A local media server only, in disposable rooms it creates
// through the room service and deletes: by default the existing one beside k3d-memql
// (LiveKit, its WHIP gateway and Caddy), or a throwaway copy of the same pinned images
// on this machine's loopback (stillProofTarget). The source is the Callkey publisher's
// synthetic picture, published through the WHIP ingress exactly as a resource is:
// CreateResourceIngress for a camera resource, then tools/publisher/publish.py holding
// only the stream key. No camera is opened and the test keeps no picture: sample JPEGs
// and the ordinary participant's received stream are written only where
// MEMQL_TEST_STILL_PROOF_OUT names a directory outside the repository.
//
// HOW THE CLIENTS REACH SIGNALLING. The local media target answers /rtc only to a
// caller that presents the internal guard credential (calls.md, "Local signalling
// admission boundary"). The LiveKit Go SDK can set no header but the bearer, so, as in
// TestMediaPermissionsPinnedLocalNarrowRestoreAndReentry, the clients here connect
// through a temporary loopback instance of the fixed signalling handler with a fixture
// for authority. A second loopback relay in front of it (stillProofTap) records what
// each client is sent, which is how the proof reads what an ordinary participant sees.
// A build of the feature has the same thing to solve: the SDK cannot present the guard.
//
// WHAT IT MEASURES. capture: single stills and a paced run against a live source, with
// an ordinary participant in the room whose received video and signalling are recorded
// throughout. presence: hidden connections coming and going with no source at all.
// receive_only: a hidden connection that tries to publish. room_cap: whether a hidden
// connection takes a place in a room's participant limit. Each has a visible control,
// because seeing nothing proves little unless the instrument is shown to see something.
//
// WHAT IT DOES NOT COVER. A real call, the calls reconcile pass and the exemption the
// design plans for the hidden connection; native admission of that connection and its
// webhooks; reaching the media server from inside the cluster's pods; the production
// media server; any network but this machine's loopback; a real camera.
//
// RUN IT (about seven minutes with the defaults):
//
//	MEMQL_TEST_MEDIA_STILL_PROOF_LOCAL=1 \
//	CALLKEY_RESOURCE_PYTHON=/path/to/venv/bin/python \
//	CALLKEY_RESOURCE_PUBLISHER=/path/to/memql-callkey/tools/publisher/publish.py \
//	MEMQL_TEST_STILL_PROOF_OUT=/path/outside/the/repository \
//	go test ./integrations/calls -run TestStillCaptureProofLocal -count=1 -timeout 20m -v
//
// It is skipped without the first variable, so make test and the pipeline never run it.
//
// Further variables, all optional and all prefixed MEMQL_TEST_STILL_PROOF_: MEDIA_URL,
// MEDIA_KEY and MEDIA_SECRET point it at a throwaway copy (the evidence note has the
// recipe, and why the proof's own run needed one); SESSIONS repeats the capture run
// with a fresh room, ingress and publisher each time; SINGLES, PACED_SECONDS,
// INTERVAL_SECONDS and BASELINE_SECONDS size a session; WIDTH, HEIGHT, FPS and KBPS
// size the source; INPUT swaps the publisher's flat pattern for a busy synthetic one.
//
// WHAT THE PROOF FOUND, in one paragraph, so nobody builds on this file without it:
// the hidden connection, the single subscription, the pure-Go decode and the JPEG all
// work and no participant is told of the connection; but how long a still takes is
// decided by the WHIP gateway, which answers a key frame request in a few hundred
// milliseconds when it has processor time to spare and in anything up to its own key
// frame interval (100 frames, 6.7 seconds at 15 frames a second) when it has not.

const (
	stillProofMediaURL = "http://127.0.0.1:7880"
	// The design's bound: a key frame within about two seconds of starting.
	stillProofKeyFrameBound = 2 * time.Second
	stillProofLongestSide   = 640
	stillProofJPEGQuality   = 80
)

func TestStillCaptureProofLocal(t *testing.T) {
	if os.Getenv("MEMQL_TEST_MEDIA_STILL_PROOF_LOCAL") != "1" {
		t.Skip("opt in to the local still-capture proof (a design-record proof, not a shipped path)")
	}
	python, publisher := os.Getenv("CALLKEY_RESOURCE_PYTHON"), os.Getenv("CALLKEY_RESOURCE_PUBLISHER")
	if python == "" || publisher == "" {
		t.Fatal("set CALLKEY_RESOURCE_PYTHON and CALLKEY_RESOURCE_PUBLISHER: the proof publishes its source through the WHIP ingress")
	}
	cfg := stillProofConfig{
		Width: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_WIDTH", 1280), Height: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_HEIGHT", 720),
		FPS: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_FPS", 15), Kbps: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_KBPS", 1000),
		Singles:         stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_SINGLES", 12),
		PacedSeconds:    stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_PACED_SECONDS", 120),
		IntervalSeconds: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_INTERVAL_SECONDS", 5),
		BaselineSeconds: stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_BASELINE_SECONDS", 30),
		Seed:            int64(stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_SEED", 20261201)),
		Input:           os.Getenv("MEMQL_TEST_STILL_PROOF_INPUT"),
		Sessions:        max(1, stillProofEnvInt(t, "MEMQL_TEST_STILL_PROOF_SESSIONS", 1)),
	}
	out := os.Getenv("MEMQL_TEST_STILL_PROOF_OUT")
	if out != "" {
		if err := os.MkdirAll(out, 0o700); err != nil {
			t.Fatal("the output directory could not be made")
		}
	}
	budget := time.Duration(cfg.Sessions*(cfg.BaselineSeconds+cfg.PacedSeconds+cfg.Singles*12+120)+240) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	quiet := logger.LogRLogger(logr.Discard())
	lksdk.SetLogger(quiet)
	defer lksdk.SetLogger(logger.GetLogger())

	target, mediaURL, key, secret := stillProofTarget(ctx, t)
	env := &stillProofEnv{t: t, mediaURL: mediaURL, key: key, secret: secret, quiet: quiet, control: lksdk.NewRoomServiceClient(mediaURL, key, secret)}
	guard := sha256.Sum256([]byte("memql-media-signal-v1:" + secret))
	// The fixed signalling handler with a fixture for authority: it admits only the
	// passes this test minted, each to the one room and identity it was minted for.
	handler := httptest.NewServer(server.NewMediaSignalHandler(permissionSignalFixture(func(_ context.Context, token string) (*callrules.MediaSignalAdmission, error) {
		v, ok := env.passes.Load(token)
		if !ok {
			return nil, errors.New("unrecognized proof credential")
		}
		who := v.(stillProofWho)
		return &callrules.MediaSignalAdmission{
			UpstreamURL: env.mediaURL, UpstreamToken: token, UpstreamGuard: hex.EncodeToString(guard[:]),
			Room: who.room, Identity: who.identity, ExpiresAt: time.Now().Add(15 * time.Second),
			Forward: func(ctx context.Context, run func(context.Context) error) error { return run(ctx) },
			Confirm: func(context.Context) error { return nil },
			Close:   func(context.Context, bool) error { return nil },
		}, nil
	})))
	defer handler.Close()
	env.tap = &stillProofTap{upstream: handler.URL, logs: map[string]*stillProofTapLog{}}
	tap := httptest.NewServer(env.tap)
	defer tap.Close()
	env.signalURL = tap.URL + "/media"

	report := &stillProofReport{Target: target, Config: cfg, StartedAt: time.Now().UTC(), GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	t.Logf("media server: %s", target)
	defer func() {
		if out == "" {
			return
		}
		if data, err := json.MarshalIndent(report, "", " "); err == nil {
			_ = os.WriteFile(filepath.Join(out, "still-capture-proof-report.json"), data, 0o600)
		}
	}()

	// One capture session by default. More than one repeats it, each with a room, an
	// ingress and a publisher of its own, because how quickly the gateway answers a
	// key frame request turned out to be a property of a gateway session.
	for session := 1; session <= cfg.Sessions; session++ {
		name, where := "capture", out
		if cfg.Sessions > 1 {
			name = fmt.Sprintf("capture_%02d", session)
			if out != "" {
				where = filepath.Join(out, fmt.Sprintf("session-%02d", session))
				if err := os.MkdirAll(where, 0o700); err != nil {
					t.Fatal("the session's output directory could not be made")
				}
			}
		}
		t.Run(name, func(t *testing.T) { stillProofCaptureRun(ctx, t, env, cfg, python, publisher, where, report) })
		report.Sessions = append(report.Sessions, stillProofSessionOf(session, report.Captures))
		last := &report.Sessions[len(report.Sessions)-1]
		if cfg.Sessions > 1 {
			last.Captures = report.Captures
		}
		t.Logf("session %d: %d stills, %d failed, %d over two seconds; key frame held median %.0f ms, worst %.0f ms; the ordinary participant saw a key frame a median of %.0f ms after each subscription (worst %.0f); picture age median %.0f ms (worst %.0f)",
			session, last.Stills, last.Failed, last.OverBound, last.KeyHeldMs[0], last.KeyHeldMs[2], last.ObserverKeyMs[0], last.ObserverKeyMs[2], last.PictureAgeMs[0], last.PictureAgeMs[2])
	}
	t.Run("presence", func(t *testing.T) { stillProofPresence(ctx, t, env, report) })
	t.Run("receive_only", func(t *testing.T) { stillProofReceiveOnly(ctx, t, env, report) })
	t.Run("room_cap", func(t *testing.T) { stillProofRoomCap(ctx, t, env, report) })
}

type stillProofConfig struct {
	Width, Height, FPS, Kbps                                int
	Singles, PacedSeconds, IntervalSeconds, BaselineSeconds int
	Seed                                                    int64
	Sessions                                                int
	// Input is empty for the publisher's own pattern, which is flat colour and so
	// encodes far smaller than a camera's picture. Otherwise it is an FFmpeg lavfi
	// graph (testsrc2 with noise, say) the publisher generates instead: still
	// synthetic, never a device, and busy enough to give sizes and decode times
	// nearer a real scene. The pattern checks do not apply to it.
	Input string
}

type stillProofWho struct{ room, identity string }

type stillProofEnv struct {
	t           *testing.T
	mediaURL    string
	key, secret string
	quiet       logger.Logger
	control     *lksdk.RoomServiceClient
	tap         *stillProofTap
	signalURL   string
	passes      sync.Map // pass -> stillProofWho
}

// stillProofTarget is the media server the proof runs against. By default it is the
// existing local one, through its control port, with the credentials the local cluster
// holds. Where MEMQL_TEST_STILL_PROOF_MEDIA_URL names one, it is a throwaway copy of the
// same pinned images on this machine's loopback, with throwaway keys: the proof's own
// run needed one, because the existing local WHIP gateway accepted a publisher and
// published nothing. Nothing but 127.0.0.1 is accepted, so the proof cannot be pointed
// at a real server.
func stillProofTarget(ctx context.Context, t *testing.T) (target, mediaURL, key, secret string) {
	t.Helper()
	mediaURL = os.Getenv("MEMQL_TEST_STILL_PROOF_MEDIA_URL")
	if mediaURL == "" {
		key, secret = stillProofLocalCredentials(ctx, t)
		return "the existing local media server", stillProofMediaURL, key, secret
	}
	parsed, err := url.Parse(mediaURL)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.Port() == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.User != nil {
		t.Fatal("a throwaway media server is http://127.0.0.1:<port> and nothing else")
	}
	if mediaURL == stillProofMediaURL {
		t.Fatal("that address is the existing local media server: leave MEMQL_TEST_STILL_PROOF_MEDIA_URL unset for it")
	}
	key, secret = os.Getenv("MEMQL_TEST_STILL_PROOF_MEDIA_KEY"), os.Getenv("MEMQL_TEST_STILL_PROOF_MEDIA_SECRET")
	if key == "" || secret == "" {
		t.Fatal("a throwaway media server needs MEMQL_TEST_STILL_PROOF_MEDIA_KEY and MEMQL_TEST_STILL_PROOF_MEDIA_SECRET")
	}
	return "a throwaway copy of the pinned media images at " + mediaURL, mediaURL, key, secret
}

// stillProofLocalCredentials reads the local cluster's media Secret, as the other local
// media tests do, and refuses a configuration that is not the local media server.
func stillProofLocalCredentials(ctx context.Context, t *testing.T) (string, string) {
	t.Helper()
	raw, err := exec.CommandContext(ctx, "kubectl", "--context", "k3d-memql", "-n", "memql", "get", "secret", "memql-calls-media", "-o", "json").Output()
	if err != nil {
		t.Fatal("local media Secret unavailable")
	}
	var secret struct {
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(raw, &secret) != nil {
		t.Fatal("local media Secret malformed")
	}
	read := func(name string) string {
		v, e := base64.StdEncoding.DecodeString(secret.Data[name])
		if e != nil {
			t.Fatal("local media Secret malformed")
		}
		return string(v)
	}
	if read(EnvMediaAPIURL) != "http://host.k3d.internal:7880" {
		t.Fatal("refusing nonlocal media configuration")
	}
	key, value := read(EnvMediaAPIKey), read(EnvMediaAPISecret)
	if key == "" || value == "" {
		t.Fatal("local media credentials missing")
	}
	return key, value
}

func stillProofEnvInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		t.Fatalf("%s must be a whole number", name)
	}
	return v
}

// connect mints a pass with the engine's own MintPass for the seat kind and joins
// through the tap. The pass is good for this room and identity only.
func (e *stillProofEnv) connect(kind callrules.SeatKind, room, identity string, cb *lksdk.RoomCallback, autoSubscribe bool) (*lksdk.Room, string, error) {
	pass, err := MintPass(e.key, e.secret, kind, room, identity, identity, nil, 10*time.Minute)
	if err != nil {
		return nil, "", err
	}
	e.passes.Store(pass, stillProofWho{room, identity})
	e.tap.name(pass, identity)
	r, err := lksdk.ConnectToRoomWithToken(e.signalURL, pass, cb, lksdk.WithAutoSubscribe(autoSubscribe), lksdk.WithConnectTimeout(10*time.Second), lksdk.WithLogger(e.quiet))
	return r, pass, err
}

func (e *stillProofEnv) createRoom(ctx context.Context, t *testing.T, name string, limit uint32) {
	t.Helper()
	if _, err := e.control.CreateRoom(ctx, &livekit.CreateRoomRequest{Name: name, MaxParticipants: limit, EmptyTimeout: 30, DepartureTimeout: 5}); err != nil {
		t.Fatal("disposable room creation failed")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := e.control.DeleteRoom(cleanup, &livekit.DeleteRoomRequest{Room: name}); err != nil && !isNotFound(err) {
			t.Error("disposable room deletion failed")
		}
		left, err := e.control.ListRooms(cleanup, &livekit.ListRoomsRequest{Names: []string{name}})
		if err != nil || len(left.GetRooms()) != 0 {
			t.Error("disposable room cleanup readback failed")
		}
	})
}

// Each room-service call gets a short context of its own. The SDK's client parks a
// goroutine on the caller's context until that context ends, so calls made under the
// test's long one would look like three goroutines left behind by every still.
func (e *stillProofEnv) identities(ctx context.Context, room string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := e.control.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range res.GetParticipants() {
		out = append(out, p.GetIdentity())
	}
	slices.Sort(out)
	return out, nil
}

func (e *stillProofEnv) participant(ctx context.Context, room, identity string) (*livekit.ParticipantInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return e.control.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: room, Identity: identity})
}

// ---------------------------------------------------------------------------------
// The signalling tap.

// stillProofTap relays one client's signalling to the fixed handler and keeps what the
// client was sent. It is the proof's instrument for "what does an ordinary participant
// see": every participant update, room update and other message, as text.
type stillProofTap struct {
	upstream string
	mu       sync.Mutex
	logs     map[string]*stillProofTapLog
}

type stillProofTapFrame struct {
	At time.Time
	// Up is true for what the client sent and false for what it was sent.
	Up   bool
	Kind string
	Text string
}

type stillProofTapLog struct {
	mu                                       sync.Mutex
	identity                                 string
	frames                                   []stillProofTapFrame
	upBytes, downBytes, upFrames, downFrames int
}

func (tp *stillProofTap) name(pass, identity string) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	tp.logs[pass] = &stillProofTapLog{identity: identity}
}

func (tp *stillProofTap) log(pass string) *stillProofTapLog {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	return tp.logs[pass]
}

func (tp *stillProofTap) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pass := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	record := tp.log(pass)
	if record == nil {
		http.NotFound(w, r)
		return
	}
	target := tp.upstream + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	header := http.Header{"Authorization": {r.Header.Get("Authorization")}}
	if !websocket.IsWebSocketUpgrade(r) {
		// The SDK's validation request after a failed join: pass it through.
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		req.Header = header
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
		return
	}
	up, res, err := websocket.DefaultDialer.DialContext(r.Context(), "ws"+strings.TrimPrefix(target, "http"), header)
	if err != nil {
		if res != nil {
			res.Body.Close()
		}
		http.NotFound(w, r)
		return
	}
	defer up.Close()
	down, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer down.Close()
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			kind, data, err := down.ReadMessage()
			if err != nil {
				return
			}
			record.add(true, kind, data)
			if up.WriteMessage(kind, data) != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			kind, data, err := up.ReadMessage()
			if err != nil {
				return
			}
			record.add(false, kind, data)
			if down.WriteMessage(kind, data) != nil {
				return
			}
		}
	}()
	<-done
}

func (l *stillProofTapLog) add(up bool, kind int, data []byte) {
	frame := stillProofTapFrame{At: time.Now(), Up: up, Kind: "undecoded"}
	var message proto.Message = &livekit.SignalResponse{}
	if up {
		message = &livekit.SignalRequest{}
	}
	var err error
	if kind == websocket.TextMessage {
		err = protojson.Unmarshal(data, message)
	} else {
		err = proto.Unmarshal(data, message)
	}
	if err == nil {
		reflected := message.ProtoReflect()
		if field := reflected.WhichOneof(reflected.Descriptor().Oneofs().ByName("message")); field != nil {
			frame.Kind = string(field.Name())
		}
		if text, e := protojson.Marshal(message); e == nil && !up {
			frame.Text = string(text)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if up {
		l.upBytes += len(data)
		l.upFrames++
	} else {
		l.downBytes += len(data)
		l.downFrames++
	}
	l.frames = append(l.frames, frame)
}

func (l *stillProofTapLog) snapshot() (frames []stillProofTapFrame, up, down int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.frames), l.upBytes, l.downBytes
}

// stillProofSent is what one participant was sent over signalling, read from the tap.
type stillProofSent struct {
	UpdatesByIdentity map[string]int
	MessagesByKind    map[string]int
	UpdateTimes       []time.Time
	RoomUpdates       int
	RoomCounts        []uint32
	// Mentions counts the messages that name a hidden connection, by its identity or
	// by the id the media server gave it. It is the proof's measure of "nobody saw it".
	Mentions int
}

func stillProofSentTo(frames []stillProofTapFrame, hidden map[string]string) stillProofSent {
	sent := stillProofSent{UpdatesByIdentity: map[string]int{}, MessagesByKind: map[string]int{}}
	for _, frame := range frames {
		if frame.Up {
			continue
		}
		sent.MessagesByKind[frame.Kind]++
		named := strings.Contains(frame.Text, "still-proof-hidden")
		for identity, sid := range hidden {
			named = named || strings.Contains(frame.Text, identity) || (sid != "" && strings.Contains(frame.Text, sid))
		}
		if named {
			sent.Mentions++
		}
		var message livekit.SignalResponse
		if protojson.Unmarshal([]byte(frame.Text), &message) != nil {
			continue
		}
		if update := message.GetUpdate(); update != nil {
			sent.UpdateTimes = append(sent.UpdateTimes, frame.At)
			for _, p := range update.GetParticipants() {
				sent.UpdatesByIdentity[p.GetIdentity()]++
			}
		}
		if room := message.GetRoomUpdate(); room != nil {
			sent.RoomUpdates++
			sent.RoomCounts = append(sent.RoomCounts, room.GetRoom().GetNumParticipants())
		}
	}
	return sent
}

// ---------------------------------------------------------------------------------
// VP8 over RTP, in the test's own hands.

// stillProofVP8Descriptor reads the RFC 7741 payload descriptor: where the VP8 bytes
// begin, whether this packet starts a frame (S set, partition 0), and the picture id
// when one is carried. It is written out here so the proof names no RTP library the
// module does not already require directly.
func stillProofVP8Descriptor(p []byte) (offset int, start bool, pictureID int, ok bool) {
	pictureID = -1
	if len(p) < 1 {
		return 0, false, pictureID, false
	}
	extended, begins, partition := p[0]&0x80 != 0, p[0]&0x10 != 0, p[0]&0x07
	n := 1
	if extended {
		if len(p) < 2 {
			return 0, false, pictureID, false
		}
		flags := p[1]
		n = 2
		if flags&0x80 != 0 { // picture id, 7 or 15 bits
			if len(p) <= n {
				return 0, false, pictureID, false
			}
			if p[n]&0x80 != 0 {
				if len(p) <= n+1 {
					return 0, false, pictureID, false
				}
				pictureID = int(p[n]&0x7f)<<8 | int(p[n+1])
				n += 2
			} else {
				pictureID = int(p[n] & 0x7f)
				n++
			}
		}
		if flags&0x40 != 0 { // TL0PICIDX
			n++
		}
		if flags&0x30 != 0 { // TID / KEYIDX
			n++
		}
	}
	if len(p) <= n {
		return 0, false, pictureID, false
	}
	return n, begins && partition == 0, pictureID, true
}

type stillProofFrame struct {
	Timestamp       uint32
	Key             bool
	Data            []byte
	Bytes, Packets  int
	PictureID       int
	FirstAt, DoneAt time.Time
}

// stillProofAssembler turns one track's RTP packets into whole VP8 frames. A frame
// with a missing or late packet is dropped and counted, never patched.
type stillProofAssembler struct {
	// keep retains every frame's bytes; keepKeys retains key frames' bytes only.
	keep, keepKeys                       bool
	cur                                  *stillProofFrame
	nextSeq, lastSeq                     uint16
	haveSeq                              bool
	Packets, Bytes                       int
	Missing, OutOfOrder, Broken, Unknown int
	// Padding counts packets with no payload; Adrift counts packets that continue a
	// frame whose start this connection never saw.
	Padding, Adrift int
}

func (a *stillProofAssembler) push(seq uint16, ts uint32, marker bool, payload []byte, wire int, now time.Time) *stillProofFrame {
	a.Packets++
	a.Bytes += wire
	if a.haveSeq {
		switch d := seq - a.lastSeq; {
		case d == 1:
		case d > 1 && d < 0x8000:
			a.Missing += int(d - 1)
		default:
			a.OutOfOrder++
		}
	}
	if !a.haveSeq || seq-a.lastSeq < 0x8000 {
		a.lastSeq = seq
	}
	a.haveSeq = true
	if len(payload) == 0 { // padding only: it spends a sequence number and nothing else
		a.Padding++
		if a.cur != nil && seq == a.nextSeq {
			a.nextSeq++
		}
		return nil
	}
	offset, start, picture, ok := stillProofVP8Descriptor(payload)
	if !ok {
		a.Unknown++
		a.cur = nil
		return nil
	}
	body := payload[offset:]
	if start {
		if a.cur != nil {
			a.Broken++
		}
		a.cur = &stillProofFrame{Timestamp: ts, Key: body[0]&0x01 == 0, PictureID: picture, FirstAt: now}
		a.nextSeq = seq
	}
	if a.cur == nil {
		a.Adrift++
		return nil
	}
	if seq != a.nextSeq || ts != a.cur.Timestamp {
		a.Broken++
		a.cur = nil
		return nil
	}
	a.nextSeq++
	a.cur.Packets++
	a.cur.Bytes += len(body)
	if a.keep || (a.keepKeys && a.cur.Key) {
		a.cur.Data = append(a.cur.Data, body...)
	}
	if !marker {
		return nil
	}
	frame := a.cur
	a.cur = nil
	frame.DoneAt = now
	return frame
}

// stillProofDecode decodes one VP8 key frame in memory with golang.org/x/image/vp8,
// which decodes key frames only: exactly what a still needs and no more.
func stillProofDecode(frame []byte) (*image.YCbCr, error) {
	d := vp8.NewDecoder()
	d.Init(bytes.NewReader(frame), len(frame))
	header, err := d.DecodeFrameHeader()
	if err != nil {
		return nil, err
	}
	if !header.KeyFrame {
		return nil, errors.New("not a key frame")
	}
	return d.DecodeFrame()
}

// stillProofDescribe says what a VP8 frame's own header claims, for a frame the decoder
// refused: the frame tag (RFC 6386 section 9.1) and, for a key frame, its dimensions.
func stillProofDescribe(frame *stillProofFrame) string {
	d := frame.Data
	text := fmt.Sprintf("%d bytes in %d packets", len(d), frame.Packets)
	if len(d) < 10 {
		return text + "; too short for a key frame header"
	}
	tag := uint32(d[0]) | uint32(d[1])<<8 | uint32(d[2])<<16
	text += fmt.Sprintf("; key frame %v, version %d, shown %v, first partition %d bytes", tag&1 == 0, (tag>>1)&7, (tag>>4)&1 == 1, tag>>5)
	text += fmt.Sprintf("; start code %x; %dx%d", d[3:6], (uint32(d[6])|uint32(d[7])<<8)&0x3fff, (uint32(d[8])|uint32(d[9])<<8)&0x3fff)
	return text
}

// stillProofJPEG scales a picture to at most longest pixels on its longer side (0 keeps
// its size) and encodes a JPEG. image/jpeg writes no metadata.
func stillProofJPEG(src image.Image, longest int) ([]byte, image.Point, error) {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if longest > 0 && max(w, h) > longest {
		scale := float64(longest) / float64(max(w, h))
		dst := image.NewRGBA(image.Rect(0, 0, max(1, int(math.Round(float64(w)*scale))), max(1, int(math.Round(float64(h)*scale)))))
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, bounds, draw.Src, nil)
		src = dst
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, src, &jpeg.Options{Quality: stillProofJPEGQuality}); err != nil {
		return nil, image.Point{}, err
	}
	return out.Bytes(), src.Bounds().Size(), nil
}

// stillProofPattern checks that a decoded picture is the publisher's synthetic one
// (publish.py RenderedSource): a dark background, a light caption along the bottom and
// one teal block about 80 pixels wide on rows 90 to 170, whose left edge moves 50
// pixels a second. The block's position is what shows two stills are different
// pictures taken at different moments.
func stillProofPattern(img *image.YCbCr) (ok bool, blockX, blockWidth int) {
	b := img.Bounds()
	if b.Dx() < 320 || b.Dy() < 180 {
		return false, -1, 0
	}
	at := func(x, y int) (uint8, uint8, uint8) {
		c := img.YCbCrAt(b.Min.X+x, b.Min.Y+y)
		return color.YCbCrToRGB(c.Y, c.Cb, c.Cr)
	}
	r, g, bl := at(b.Dx()-20, 20)
	dark := r < 70 && g < 80 && bl < 100
	best, bestStart, run, runStart := 0, -1, 0, 0
	for x := 0; x < b.Dx(); x++ {
		r, g, bl := at(x, 130)
		if g > 120 && bl > 100 && r < 110 && int(g)-int(r) > 50 {
			if run == 0 {
				runStart = x
			}
			if run++; run > best {
				best, bestStart = run, runStart
			}
		} else {
			run = 0
		}
	}
	light := 0
	for y := b.Dy() - 40; y < b.Dy()-18; y++ {
		for x := 18; x < min(b.Dx(), 460); x++ {
			if c := img.YCbCrAt(b.Min.X+x, b.Min.Y+y); c.Y > 170 {
				light++
			}
		}
	}
	return dark && light > 150 && best >= 60 && best <= 100, bestStart, best
}

// visibleControl has an ordinary participant come and go, and waits until the watching
// participant has been told of both. Participant updates are sent in order, so once the
// control's leaving has arrived, nothing about an earlier connection is still on its way.
func (e *stillProofEnv) visibleControl(room string, watcher *stillProofObserver) error {
	const identity = "still-proof-visible-control"
	seen := func(list *[]string) bool {
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			watcher.mu.Lock()
			found := slices.Contains(*list, identity)
			watcher.mu.Unlock()
			if found {
				return true
			}
		}
		return false
	}
	control, _, err := e.connect(callrules.KindPerson, room, identity, lksdk.NewRoomCallback(), false)
	if err != nil {
		return errors.New("the visible control participant could not connect")
	}
	joined := seen(&watcher.joined)
	control.Disconnect()
	if !joined || !seen(&watcher.left) {
		return errors.New("the visible control participant was not seen to come and go")
	}
	return nil
}

// ---------------------------------------------------------------------------------
// One still.

type stillProofCapture struct {
	Index    int    `json:"index"`
	Phase    string `json:"phase"`
	Identity string `json:"identity"`
	SID      string `json:"sid"`
	Error    string `json:"error,omitempty"`

	Start           time.Time `json:"start"`
	subscribeSentAt time.Time
	heldAt, goneAt  time.Time

	// Milliseconds from Start.
	ConnectedMs     float64 `json:"connectedMs"`
	SubscribeSentMs float64 `json:"subscribeSentMs"`
	SubscribedMs    float64 `json:"subscribedMs"`
	FirstPacketMs   float64 `json:"firstPacketMs"`
	KeyHeldMs       float64 `json:"keyHeldMs"`
	JPEGReadyMs     float64 `json:"jpegReadyMs"`
	DisconnectedMs  float64 `json:"disconnectedMs"`
	GoneMs          float64 `json:"goneMs"`
	DecodeMs        float64 `json:"decodeMs"`
	ScaleEncodeMs   float64 `json:"scaleEncodeMs"`

	FirstFrameWasKey bool `json:"firstFrameWasKey"`
	FramesBeforeKey  int  `json:"framesBeforeKey"`
	KeyFrameBytes    int  `json:"keyFrameBytes"`
	KeyFramePackets  int  `json:"keyFramePackets"`
	RTPPackets       int  `json:"rtpPackets"`
	RTPBytes         int  `json:"rtpBytes"`
	MissingPackets   int  `json:"missingPackets"`
	BrokenFrames     int  `json:"brokenFrames"`
	PaddingPackets   int  `json:"paddingPackets"`
	AdriftPackets    int  `json:"packetsOfFramesNeverStarted"`
	// DecodeDetail describes a key frame that would not decode: its size and what its
	// own header claims. The frame itself is written beside the report where an
	// output directory is named, so a second decoder can be asked about it.
	DecodeDetail    string `json:"decodeDetail,omitempty"`
	undecodable     []byte
	SignalUpBytes   int `json:"signalUpBytes"`
	SignalDownBytes int `json:"signalDownBytes"`
	TotalBytes      int `json:"totalBytesReceived"`

	TracksSubscribed      int `json:"tracksSubscribed"`
	VideoTracksSubscribed int `json:"videoTracksSubscribed"`
	AudioTracksSubscribed int `json:"audioTracksSubscribed"`
	DataPacketsReceived   int `json:"dataPacketsReceived"`

	Width         int  `json:"width"`
	Height        int  `json:"height"`
	JPEGWidth     int  `json:"jpegWidth"`
	JPEGHeight    int  `json:"jpegHeight"`
	JPEGBytes     int  `json:"jpegBytes"`
	FullJPEGBytes int  `json:"fullFrameJpegBytes"`
	PatternOK     bool `json:"patternOk"`
	BlockX        int  `json:"blockX"`
	BlockWidth    int  `json:"blockWidth"`
	// PictureAgeMs is how old the picture was when its key frame was held: the time
	// since the publisher drew it. It is known only where the publisher printed when
	// its source started (stillProofSourceStarted), and is -1 otherwise.
	PictureAgeMs float64 `json:"pictureAgeMs"`

	// What the media server said about this connection while it was up.
	ServerHidden         bool   `json:"serverHidden"`
	ServerCanSubscribe   bool   `json:"serverCanSubscribe"`
	ServerCanPublish     bool   `json:"serverCanPublish"`
	ServerCanPublishData bool   `json:"serverCanPublishData"`
	ServerKind           string `json:"serverKind"`
	ServerTracks         int    `json:"serverPublishedTracks"`

	// The connection's signalling, as "<ms from start> <direction><message>": > is what
	// the connection sent, < is what it was sent. Pings and their answers are left out.
	Signalling []string `json:"signalling"`

	// Filled afterwards from what the ordinary participant received.
	ObserverKeyAfterSubscribeMs float64 `json:"observerKeyFrameAfterSubscribeMs"`
	ObserverUpdatesInWindow     int     `json:"observerParticipantUpdatesInWindow"`
}

func stillProofMs(from, to time.Time) float64 {
	return math.Round(float64(to.Sub(from).Microseconds())/10) / 100
}

// capture is the whole of section 4 for one still: join hidden and receive-only with
// automatic subscription off, subscribe to the source's one camera track, hold the next
// key frame, decode, encode, leave. Nothing is kept but the numbers; the JPEG is
// returned for the caller to count and, where asked, to write outside the repository.
func (e *stillProofEnv) capture(ctx context.Context, room, source, identity string) (c stillProofCapture, jpegBytes []byte) {
	c = stillProofCapture{Identity: identity, Start: time.Now(), BlockX: -1, PictureAgeMs: -1}
	fail := func(where string, err error) (stillProofCapture, []byte) {
		c.Error = where
		if err != nil {
			c.Error += ": " + err.Error()
		}
		return c, nil
	}
	type subscription struct {
		track *webrtc.TrackRemote
		pub   *lksdk.RemoteTrackPublication
	}
	var mu sync.Mutex
	subscribed := make(chan subscription, 8)
	cb := lksdk.NewRoomCallback()
	cb.OnTrackSubscribed = func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
		mu.Lock()
		c.TracksSubscribed++
		if track.Kind() == webrtc.RTPCodecTypeVideo {
			c.VideoTracksSubscribed++
		} else {
			c.AudioTracksSubscribed++
		}
		mu.Unlock()
		select {
		case subscribed <- subscription{track, pub}:
		default:
		}
	}
	cb.OnDataPacket = func(lksdk.DataPacket, lksdk.DataReceiveParams) {
		mu.Lock()
		c.DataPacketsReceived++
		mu.Unlock()
	}
	// The sampler kind is the engine's existing hidden, receive-only grant: it may
	// subscribe, and may publish neither media nor data (component/calls grants.go).
	hidden, pass, err := e.connect(callrules.KindSampler, room, identity, cb, false)
	if err != nil {
		return fail("hidden_connection", err)
	}
	disconnected := false
	leave := func() {
		if !disconnected {
			disconnected = true
			hidden.Disconnect()
			c.DisconnectedMs = stillProofMs(c.Start, time.Now())
		}
	}
	defer leave()
	c.ConnectedMs = stillProofMs(c.Start, time.Now())
	c.SID = hidden.LocalParticipant.SID()

	// Exactly one track is asked for: the source's camera video.
	var camera *lksdk.RemoteTrackPublication
	for deadline := time.Now().Add(3 * time.Second); camera == nil && time.Now().Before(deadline); {
		if p := hidden.GetParticipantByIdentity(source); p != nil {
			for _, pub := range p.TrackPublications() {
				if remote, ok := pub.(*lksdk.RemoteTrackPublication); ok && pub.Kind() == lksdk.TrackKindVideo && pub.Source() == livekit.TrackSource_CAMERA {
					camera = remote
				}
			}
		}
		if camera == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if camera == nil {
		return fail("hidden_connection", errors.New("the source's camera track was not listed"))
	}
	if err := camera.SetSubscribed(true); err != nil {
		return fail("hidden_connection", err)
	}
	c.subscribeSentAt = time.Now()
	c.SubscribeSentMs = stillProofMs(c.Start, c.subscribeSentAt)
	var sub subscription
	select {
	case sub = <-subscribed:
	case <-time.After(10 * time.Second):
		return fail("no_key_frame_in_time", errors.New("the subscription never produced a track"))
	case <-ctx.Done():
		return fail("no_key_frame_in_time", ctx.Err())
	}
	c.SubscribedMs = stillProofMs(c.Start, time.Now())
	if sub.track.Kind() != webrtc.RTPCodecTypeVideo || !strings.EqualFold(sub.track.Codec().MimeType, webrtc.MimeTypeVP8) {
		return fail("no_key_frame_in_time", fmt.Errorf("unexpected track %s", sub.track.Codec().MimeType))
	}

	// Read until one whole key frame is held, and not a packet longer.
	assembler := &stillProofAssembler{keep: true}
	var key *stillProofFrame
	_ = sub.track.SetReadDeadline(time.Now().Add(10 * time.Second))
	first := true
	for key == nil {
		packet, _, err := sub.track.ReadRTP()
		if err != nil {
			return fail("no_key_frame_in_time", err)
		}
		now := time.Now()
		if first {
			first = false
			c.FirstPacketMs = stillProofMs(c.Start, now)
		}
		frame := assembler.push(packet.SequenceNumber, packet.Timestamp, packet.Marker, packet.Payload, packet.MarshalSize(), now)
		if frame == nil {
			continue
		}
		if frame.Key {
			key = frame
		} else {
			c.FramesBeforeKey++
		}
	}
	c.heldAt = key.DoneAt
	c.KeyHeldMs = stillProofMs(c.Start, key.DoneAt)
	c.FirstFrameWasKey = c.FramesBeforeKey == 0 && assembler.Broken == 0
	c.KeyFrameBytes, c.KeyFramePackets = key.Bytes, key.Packets
	c.RTPPackets, c.RTPBytes, c.MissingPackets, c.BrokenFrames = assembler.Packets, assembler.Bytes, assembler.Missing, assembler.Broken
	c.PaddingPackets, c.AdriftPackets = assembler.Padding, assembler.Adrift

	decodeAt := time.Now()
	picture, err := stillProofDecode(key.Data)
	if err != nil {
		c.undecodable = key.Data
		c.DecodeDetail = stillProofDescribe(key)
		return fail("decoder", err)
	}
	c.DecodeMs = stillProofMs(decodeAt, time.Now())
	c.Width, c.Height = picture.Bounds().Dx(), picture.Bounds().Dy()
	encodeAt := time.Now()
	jpegBytes, size, err := stillProofJPEG(picture, stillProofLongestSide)
	if err != nil {
		return fail("decoder", err)
	}
	c.ScaleEncodeMs = stillProofMs(encodeAt, time.Now())
	c.JPEGReadyMs = stillProofMs(c.Start, time.Now())
	c.JPEGBytes, c.JPEGWidth, c.JPEGHeight = len(jpegBytes), size.X, size.Y

	// From here on nothing is on the still's clock. Ask the media server what it
	// holds this connection to, then leave and wait until it is gone.
	if info, err := e.participant(ctx, room, identity); err == nil {
		permission := info.GetPermission()
		c.ServerHidden, c.ServerCanSubscribe = permission.GetHidden(), permission.GetCanSubscribe()
		c.ServerCanPublish, c.ServerCanPublishData = permission.GetCanPublish(), permission.GetCanPublishData()
		c.ServerKind, c.ServerTracks = info.GetKind().String(), len(info.GetTracks())
	} else {
		c.Error = "server_readback: " + err.Error()
	}
	leave()
	for deadline := time.Now().Add(10 * time.Second); ; {
		people, err := e.identities(ctx, room)
		if err == nil && !slices.Contains(people, identity) {
			c.goneAt = time.Now()
			c.GoneMs = stillProofMs(c.Start, c.goneAt)
			break
		}
		if time.Now().After(deadline) {
			return fail("connection_left_behind", errors.New("still listed ten seconds after leaving"))
		}
		time.Sleep(25 * time.Millisecond)
	}
	if record := e.tap.log(pass); record != nil {
		var frames []stillProofTapFrame
		frames, c.SignalUpBytes, c.SignalDownBytes = record.snapshot()
		for _, frame := range frames {
			if strings.HasPrefix(frame.Kind, "ping") || strings.HasPrefix(frame.Kind, "pong") || len(c.Signalling) >= 40 {
				continue
			}
			direction := "<"
			if frame.Up {
				direction = ">"
			}
			c.Signalling = append(c.Signalling, fmt.Sprintf("%.0f %s%s", stillProofMs(c.Start, frame.At), direction, frame.Kind))
		}
	}
	c.TotalBytes = c.RTPBytes + c.SignalDownBytes
	c.PatternOK, c.BlockX, c.BlockWidth = stillProofPattern(picture)
	if full, _, err := stillProofJPEG(picture, 0); err == nil {
		c.FullJPEGBytes = len(full)
	}
	mu.Lock()
	defer mu.Unlock()
	return c, jpegBytes
}

// ---------------------------------------------------------------------------------
// The ordinary participant.

type stillProofObserver struct {
	mu                         sync.Mutex
	room                       *lksdk.Room
	pass                       string
	joined, left               []string // identities, as the SDK reported them
	published, unpublished     int
	subscribedV, subscribedA   int
	unsubscribed, muted        int
	reconnecting, disconnected int
	data                       []string // topics of data packets received
	frames                     []stillProofFrame
	video                      stillProofAssembler
	audioPackets               int
	ivf                        *ivfwriter.IVFWriter
}

func (o *stillProofObserver) callbacks() *lksdk.RoomCallback {
	cb := lksdk.NewRoomCallback()
	cb.OnParticipantConnected = func(p *lksdk.RemoteParticipant) {
		o.mu.Lock()
		o.joined = append(o.joined, p.Identity())
		o.mu.Unlock()
	}
	cb.OnParticipantDisconnected = func(p *lksdk.RemoteParticipant) {
		o.mu.Lock()
		o.left = append(o.left, p.Identity())
		o.mu.Unlock()
	}
	cb.OnTrackPublished = func(*lksdk.RemoteTrackPublication, *lksdk.RemoteParticipant) {
		o.mu.Lock()
		o.published++
		o.mu.Unlock()
	}
	cb.OnTrackUnpublished = func(*lksdk.RemoteTrackPublication, *lksdk.RemoteParticipant) {
		o.mu.Lock()
		o.unpublished++
		o.mu.Unlock()
	}
	cb.OnTrackUnsubscribed = func(*webrtc.TrackRemote, *lksdk.RemoteTrackPublication, *lksdk.RemoteParticipant) {
		o.mu.Lock()
		o.unsubscribed++
		o.mu.Unlock()
	}
	cb.OnTrackMuted = func(lksdk.TrackPublication, lksdk.Participant) {
		o.mu.Lock()
		o.muted++
		o.mu.Unlock()
	}
	cb.OnReconnecting = func() {
		o.mu.Lock()
		o.reconnecting++
		o.mu.Unlock()
	}
	cb.OnDisconnected = func() {
		o.mu.Lock()
		o.disconnected++
		o.mu.Unlock()
	}
	cb.OnDataPacket = func(_ lksdk.DataPacket, params lksdk.DataReceiveParams) {
		o.mu.Lock()
		o.data = append(o.data, params.Topic)
		o.mu.Unlock()
	}
	cb.OnTrackSubscribed = func(track *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
		video := track.Kind() == webrtc.RTPCodecTypeVideo
		o.mu.Lock()
		if video {
			o.subscribedV++
		} else {
			o.subscribedA++
		}
		o.mu.Unlock()
		go func() {
			for {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				now := time.Now()
				o.mu.Lock()
				if !video {
					o.audioPackets++
					o.mu.Unlock()
					continue
				}
				if o.ivf != nil {
					_ = o.ivf.WriteRTP(packet)
				}
				if frame := o.video.push(packet.SequenceNumber, packet.Timestamp, packet.Marker, packet.Payload, packet.MarshalSize(), now); frame != nil {
					o.frames = append(o.frames, *frame)
				}
				o.mu.Unlock()
			}
		}()
	}
	return cb
}

func (o *stillProofObserver) frameCount() (frames, keys int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, f := range o.frames {
		if f.Key {
			keys++
		}
	}
	return len(o.frames), keys
}

type stillProofWindow struct {
	Label           string  `json:"label"`
	Seconds         float64 `json:"seconds"`
	Frames          int     `json:"frames"`
	KeyFrames       int     `json:"keyFrames"`
	FramesPerSecond float64 `json:"framesPerSecond"`
	Kbps            float64 `json:"kbps"`
	MedianGapMs     float64 `json:"medianFrameGapMs"`
	P99GapMs        float64 `json:"p99FrameGapMs"`
	MaxGapMs        float64 `json:"maxFrameGapMs"`
	// Frames whose RTP timestamp is more than one and a half frame periods after the
	// one before: the encoder or the gateway skipped a frame there.
	SkippedTimestamps int     `json:"skippedTimestamps"`
	MaxTimestampGapMs float64 `json:"maxTimestampGapMs"`
}

func stillProofWindowOf(label string, frames []stillProofFrame, from, to time.Time, fps int) stillProofWindow {
	w := stillProofWindow{Label: label, Seconds: math.Round(to.Sub(from).Seconds()*10) / 10}
	var gaps []float64
	bytes := 0
	var prev *stillProofFrame
	for i := range frames {
		f := &frames[i]
		if f.FirstAt.Before(from) || !f.FirstAt.Before(to) {
			prev = f
			continue
		}
		w.Frames++
		bytes += f.Bytes
		if f.Key {
			w.KeyFrames++
		}
		if prev != nil {
			gaps = append(gaps, float64(f.FirstAt.Sub(prev.FirstAt).Microseconds())/1000)
			delta := float64(f.Timestamp-prev.Timestamp) / 90
			if delta > w.MaxTimestampGapMs && delta < 60000 {
				w.MaxTimestampGapMs = math.Round(delta*10) / 10
			}
			if delta > 1500/float64(fps) && delta < 60000 {
				w.SkippedTimestamps++
			}
		}
		prev = f
	}
	if w.Seconds > 0 {
		w.FramesPerSecond = math.Round(float64(w.Frames)/w.Seconds*100) / 100
		w.Kbps = math.Round(float64(bytes)*8/w.Seconds/10) / 100
	}
	w.MedianGapMs, _, w.MaxGapMs = stillProofSpread(gaps)
	w.P99GapMs = stillProofQuantile(gaps, 0.99)
	return w
}

// stillProofSourceStarted reads, from the publisher's output, the wall-clock moment its
// synthetic source started counting. The stock publisher does not say; a wrapper that
// runs it unchanged and prints one line, "STILL_PROOF_SOURCE_STARTED <unix seconds>",
// does, and the evidence note has that wrapper. Without the line the age of a picture
// is simply not reported.
func stillProofSourceStarted(logPath string) (time.Time, bool) {
	said, err := os.ReadFile(logPath)
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(said), "\n") {
		if rest, found := strings.CutPrefix(strings.TrimSpace(line), "STILL_PROOF_SOURCE_STARTED "); found {
			if seconds, err := strconv.ParseFloat(rest, 64); err == nil {
				return time.Unix(0, int64(seconds*1e9)), true
			}
		}
	}
	return time.Time{}, false
}

func stillProofQuantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return math.Round(sorted[min(len(sorted)-1, int(math.Ceil(q*float64(len(sorted))))-1)]*100) / 100
}

// stillProofSpread is the median, the lowest and the highest of a set of numbers.
func stillProofSpread(values []float64) (median, lowest, highest float64) {
	if len(values) == 0 {
		return 0, 0, 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	median = sorted[len(sorted)/2]
	if len(sorted)%2 == 0 {
		median = (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
	}
	round := func(v float64) float64 { return math.Round(v*100) / 100 }
	return round(median), round(sorted[0]), round(sorted[len(sorted)-1])
}

// ---------------------------------------------------------------------------------
// The report.

type stillProofSummary struct {
	Phase    string `json:"phase"`
	Captures int    `json:"captures"`
	Failed   int    `json:"failed"`
	// Each is median, lowest, highest.
	ConnectedMs       [3]float64 `json:"connectedMs"`
	SubscribedMs      [3]float64 `json:"subscribedMs"`
	KeyHeldMs         [3]float64 `json:"keyHeldMs"`
	SubscribeToKeyMs  [3]float64 `json:"subscribeToKeyHeldMs"`
	JPEGReadyMs       [3]float64 `json:"jpegReadyMs"`
	GoneMs            [3]float64 `json:"goneMs"`
	DecodeMs          [3]float64 `json:"decodeMs"`
	ScaleEncodeMs     [3]float64 `json:"scaleEncodeMs"`
	KeyFrameBytes     [3]float64 `json:"keyFrameBytes"`
	RTPBytes          [3]float64 `json:"rtpBytes"`
	SignalDownBytes   [3]float64 `json:"signalDownBytes"`
	SignalUpBytes     [3]float64 `json:"signalUpBytes"`
	TotalBytes        [3]float64 `json:"totalBytesReceived"`
	JPEGBytes         [3]float64 `json:"jpegBytes"`
	FullJPEGBytes     [3]float64 `json:"fullFrameJpegBytes"`
	PictureAgeMs      [3]float64 `json:"pictureAgeMs"`
	ObserverKeyMs     [3]float64 `json:"observerKeyFrameAfterSubscribeMs"`
	OverBound         int        `json:"keyFrameOverTwoSeconds"`
	FirstFrameWasKey  int        `json:"firstFrameWasKey"`
	PatternOK         int        `json:"patternOk"`
	ForcedKeyFrames   int        `json:"observerSawKeyFrameWithinOneSecond"`
	FreshnessWorstMs  float64    `json:"freshnessWorstDeviationMs"`
	FreshnessMedianMs float64    `json:"freshnessMedianDeviationMs"`
}

type stillProofVisibility struct {
	ObserverJoinedSeen     []string       `json:"observerSdkJoined"`
	ObserverLeftSeen       []string       `json:"observerSdkLeft"`
	UpdatesByIdentity      map[string]int `json:"observerParticipantUpdatesByIdentity"`
	MessagesByKind         map[string]int `json:"observerSignalMessagesByKind"`
	HiddenMentions         int            `json:"observerMessagesNamingAHiddenConnection"`
	RoomUpdates            int            `json:"observerRoomUpdates"`
	RoomParticipantCounts  []uint32       `json:"observerRoomUpdateParticipantCounts"`
	ControlJoinSeen        bool           `json:"controlVisibleJoinSeen"`
	ControlLeaveSeen       bool           `json:"controlVisibleLeaveSeen"`
	TracksUnsubscribed     int            `json:"observerTracksUnsubscribed"`
	TracksMuted            int            `json:"observerTracksMuted"`
	TracksUnpublished      int            `json:"observerTracksUnpublished"`
	Reconnecting           int            `json:"observerReconnecting"`
	Disconnected           int            `json:"observerDisconnectedBeforeEnd"`
	VideoPackets           int            `json:"observerVideoPackets"`
	VideoMissingPackets    int            `json:"observerVideoMissingPackets"`
	VideoOutOfOrder        int            `json:"observerVideoOutOfOrderPackets"`
	VideoBrokenFrames      int            `json:"observerVideoBrokenFrames"`
	VideoPaddingPackets    int            `json:"observerVideoPaddingPackets"`
	KeyFramesDecoded       int            `json:"observerKeyFramesDecodedInPureGo"`
	KeyFramesRefused       int            `json:"observerKeyFramesRefusedByPureGo"`
	AudioPackets           int            `json:"observerAudioPackets"`
	HiddenListedWhileUp    int            `json:"hiddenListedByRoomServiceWhileConnected"`
	LeftBehind             []string       `json:"identitiesLeftBehind"`
	GoroutinesBefore       int            `json:"goroutinesBeforeCaptures"`
	GoroutinesAfter        int            `json:"goroutinesAfterCaptures"`
	GoroutinesSettled      int            `json:"goroutinesTwentySecondsLater"`
	NaturalKeyIntervalsSec []float64      `json:"baselineKeyFrameIntervalsSeconds"`
}

type stillProofProbe struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

type stillProofReport struct {
	Target        string                    `json:"mediaServer"`
	Config        stillProofConfig          `json:"config"`
	StartedAt     time.Time                 `json:"startedAt"`
	GoVersion     string                    `json:"go"`
	Platform      string                    `json:"platform"`
	ServerVersion string                    `json:"mediaServerVersion"`
	SourcePath    string                    `json:"sourcePath"`
	Summaries     []stillProofSummary       `json:"summaries"`
	Windows       []stillProofWindow        `json:"observerWindows"`
	Visibility    stillProofVisibility      `json:"visibility"`
	Presence      *stillProofPresenceResult `json:"presence,omitempty"`
	Probes        []stillProofProbe         `json:"probes"`
	Sessions      []stillProofSession       `json:"sessions"`
	Captures      []stillProofCapture       `json:"captures"`
}

// stillProofSession is one capture session in a word: every still of one room, one
// ingress and one publisher. Each triple is median, lowest, highest, in milliseconds.
type stillProofSession struct {
	Index         int        `json:"index"`
	Stills        int        `json:"stills"`
	Failed        int        `json:"failed"`
	OverBound     int        `json:"keyFrameOverTwoSeconds"`
	KeyHeldMs     [3]float64 `json:"keyHeldMs"`
	ObserverKeyMs [3]float64 `json:"observerKeyFrameAfterSubscribeMs"`
	PictureAgeMs  [3]float64 `json:"pictureAgeMs"`
	// Captures is every still of the session, kept when more than one session ran.
	Captures []stillProofCapture `json:"captures,omitempty"`
}

func stillProofSessionOf(index int, captures []stillProofCapture) stillProofSession {
	session := stillProofSession{Index: index, Stills: len(captures)}
	var held, observed, age []float64
	for _, c := range captures {
		if c.Error != "" {
			session.Failed++
			continue
		}
		if c.KeyHeldMs > float64(stillProofKeyFrameBound.Milliseconds()) {
			session.OverBound++
		}
		held = append(held, c.KeyHeldMs)
		if c.ObserverKeyAfterSubscribeMs >= 0 {
			observed = append(observed, c.ObserverKeyAfterSubscribeMs)
		}
		if c.PictureAgeMs >= 0 {
			age = append(age, c.PictureAgeMs)
		}
	}
	triple := func(values []float64) [3]float64 {
		a, b, c := stillProofSpread(values)
		return [3]float64{a, b, c}
	}
	session.KeyHeldMs, session.ObserverKeyMs, session.PictureAgeMs = triple(held), triple(observed), triple(age)
	return session
}

func stillProofSummarize(phase string, captures []stillProofCapture, width int) stillProofSummary {
	s := stillProofSummary{Phase: phase}
	pick := func(get func(stillProofCapture) float64) [3]float64 {
		var values []float64
		for _, c := range captures {
			// A negative value means "not observed" and is left out.
			if v := get(c); c.Phase == phase && c.Error == "" && v >= 0 {
				values = append(values, v)
			}
		}
		a, b, d := stillProofSpread(values)
		return [3]float64{a, b, d}
	}
	var ok []stillProofCapture
	for _, c := range captures {
		if c.Phase != phase {
			continue
		}
		s.Captures++
		if c.Error != "" {
			s.Failed++
			continue
		}
		ok = append(ok, c)
		if c.KeyHeldMs > float64(stillProofKeyFrameBound.Milliseconds()) {
			s.OverBound++
		}
		if c.FirstFrameWasKey {
			s.FirstFrameWasKey++
		}
		if c.PatternOK {
			s.PatternOK++
		}
		if c.ObserverKeyAfterSubscribeMs >= 0 && c.ObserverKeyAfterSubscribeMs <= 1000 {
			s.ForcedKeyFrames++
		}
	}
	s.ConnectedMs = pick(func(c stillProofCapture) float64 { return c.ConnectedMs })
	s.SubscribedMs = pick(func(c stillProofCapture) float64 { return c.SubscribedMs })
	s.KeyHeldMs = pick(func(c stillProofCapture) float64 { return c.KeyHeldMs })
	s.SubscribeToKeyMs = pick(func(c stillProofCapture) float64 { return c.KeyHeldMs - c.SubscribeSentMs })
	s.JPEGReadyMs = pick(func(c stillProofCapture) float64 { return c.JPEGReadyMs })
	s.GoneMs = pick(func(c stillProofCapture) float64 { return c.GoneMs })
	s.DecodeMs = pick(func(c stillProofCapture) float64 { return c.DecodeMs })
	s.ScaleEncodeMs = pick(func(c stillProofCapture) float64 { return c.ScaleEncodeMs })
	s.KeyFrameBytes = pick(func(c stillProofCapture) float64 { return float64(c.KeyFrameBytes) })
	s.RTPBytes = pick(func(c stillProofCapture) float64 { return float64(c.RTPBytes) })
	s.SignalDownBytes = pick(func(c stillProofCapture) float64 { return float64(c.SignalDownBytes) })
	s.SignalUpBytes = pick(func(c stillProofCapture) float64 { return float64(c.SignalUpBytes) })
	s.TotalBytes = pick(func(c stillProofCapture) float64 { return float64(c.TotalBytes) })
	s.JPEGBytes = pick(func(c stillProofCapture) float64 { return float64(c.JPEGBytes) })
	s.FullJPEGBytes = pick(func(c stillProofCapture) float64 { return float64(c.FullJPEGBytes) })
	s.ObserverKeyMs = pick(func(c stillProofCapture) float64 { return c.ObserverKeyAfterSubscribeMs })
	s.PictureAgeMs = pick(func(c stillProofCapture) float64 { return c.PictureAgeMs })
	// Freshness: the block moves 50 pixels a second and wraps every width-90 pixels, so
	// between two stills it must have moved as far as the clock says. The difference,
	// in milliseconds of picture time, is how far a still is from "taken when held".
	period := float64(width - 90)
	var deviations []float64
	for i := 1; i < len(ok); i++ {
		a, b := ok[i-1], ok[i]
		if !a.PatternOK || !b.PatternOK || period <= 0 {
			continue
		}
		expected := math.Mod(b.heldAt.Sub(a.heldAt).Seconds()*50, period)
		moved := math.Mod(float64(b.BlockX-a.BlockX)+period, period)
		diff := math.Abs(moved - expected)
		diff = min(diff, period-diff)
		deviations = append(deviations, diff/50*1000)
	}
	s.FreshnessMedianMs, _, s.FreshnessWorstMs = stillProofSpread(deviations)
	return s
}

// ---------------------------------------------------------------------------------
// The measured run.

func stillProofCaptureRun(ctx context.Context, t *testing.T, env *stillProofEnv, cfg stillProofConfig, python, publisher, out string, report *stillProofReport) {
	report.Captures, report.Summaries, report.Windows, report.Visibility = nil, nil, nil, stillProofVisibility{}
	room := fmt.Sprintf("callkey-still-proof-%d", time.Now().UnixNano())
	env.createRoom(ctx, t, room, 6)

	// The ordinary participant joins first, as a person in the call would be there
	// before an agent asks for a still, and so that it sees the source arrive.
	observer := &stillProofObserver{}
	observer.video.keepKeys = true
	if out != "" {
		if w, err := ivfwriter.New(filepath.Join(out, "observer-received.ivf"), ivfwriter.WithCodec(webrtc.MimeTypeVP8)); err == nil {
			observer.ivf = w
		}
	}
	var err error
	observer.room, observer.pass, err = env.connect(callrules.KindPerson, room, "still-proof-observer", observer.callbacks(), true)
	if err != nil {
		t.Fatal("the ordinary participant could not connect")
	}
	defer observer.room.Disconnect()
	report.ServerVersion = observer.room.ServerInfo().GetVersion()
	if report.ServerVersion != "1.13.7" {
		t.Fatalf("media server %q is not the reviewed 1.13.7 pin", report.ServerVersion)
	}

	// The source, published the way a Callkey resource is: a WHIP ingress the engine
	// creates for a camera resource, and the owner-side publisher holding only the
	// stream key.
	ingress := &liveKitResources{client: lksdk.NewIngressClient(env.mediaURL, env.key, env.secret)}
	lease := fmt.Sprintf("still-proof-%d", time.Now().UnixNano())
	const source = "still-proof-source"
	spec := callrules.ResourceSpec{Label: "Still proof camera", Kind: "camera", Video: true, Audio: true, MaxWidth: cfg.Width, MaxHeight: cfg.Height, MaxFPS: cfg.FPS, MaxBitrateKbps: cfg.Kbps}
	grant, err := ingress.CreateResourceIngress(ctx, room, lease, source, spec)
	if err != nil || grant == nil {
		t.Fatal("the resource ingress could not be created")
	}
	report.SourcePath = "WHIP ingress (CreateResourceIngress, camera resource) fed by tools/publisher/publish.py with its own synthetic pattern and a tone"
	if cfg.Input != "" {
		report.SourcePath = "WHIP ingress (CreateResourceIngress, camera resource) fed by tools/publisher/publish.py generating the synthetic lavfi picture " + cfg.Input + ", video only"
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := ingress.DeleteResourceIngress(cleanup, grant.ID); err != nil {
			t.Errorf("the resource ingress could not be deleted: %v", err)
		}
		if found, err := ingress.FindResourceIngress(cleanup, room, lease); err != nil || found != nil {
			t.Errorf("the resource ingress was not removed (still listed: %v, error: %v)", found != nil, err)
		}
	})
	seconds := min(900, cfg.BaselineSeconds+cfg.PacedSeconds+cfg.Singles*12+180)
	publication := callrules.ResourcePublication{ResourceID: "still-proof", LeaseID: lease, RoomID: room, Identity: grant.Identity, Protocol: "whip", URL: grant.URL, StreamKey: grant.StreamKey, ExpiresAt: time.Now().Add(time.Duration(seconds+30) * time.Second)}
	data, err := json.Marshal(publication)
	if err != nil {
		t.Fatal("the publication could not be written")
	}
	path := filepath.Join(t.TempDir(), "publication.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal("the publication could not be written")
	}
	arguments := []string{publisher, "--publication", path, "--seconds", strconv.Itoa(seconds),
		"--width", strconv.Itoa(cfg.Width), "--height", strconv.Itoa(cfg.Height), "--fps", strconv.Itoa(cfg.FPS)}
	if cfg.Input == "" {
		arguments = append(arguments, "--tone")
	} else {
		arguments = append(arguments, "--input-env", "CALLKEY_MEDIA_INPUT", "--format", "lavfi")
	}
	command := exec.CommandContext(ctx, python, arguments...)
	// The publisher never inherits the media server's credentials, the cluster's or
	// the throwaway copy's.
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "MEMQL_CALLS_MEDIA_") && !strings.HasPrefix(v, "MEMQL_TEST_STILL_PROOF_MEDIA_") {
			command.Env = append(command.Env, v)
		}
	}
	if cfg.Input != "" {
		command.Env = append(command.Env, "CALLKEY_MEDIA_INPUT="+cfg.Input)
	}
	// The publisher prints neither its publication nor a URL (publish.py), so its
	// output is safe to keep beside the report.
	logPath := filepath.Join(t.TempDir(), "publisher.log")
	if out != "" {
		logPath = filepath.Join(out, "publisher.log")
	}
	publisherLog, err := os.Create(logPath)
	if err != nil {
		t.Fatal("the publisher log could not be made")
	}
	defer publisherLog.Close()
	command.Stdout, command.Stderr = publisherLog, publisherLog
	if err := command.Start(); err != nil {
		t.Fatal("the publisher could not start")
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()

	// Wait for video that actually crossed the gateway, then let it settle.
	for deadline := time.Now().Add(45 * time.Second); ; {
		if frames, keys := observer.frameCount(); frames >= cfg.FPS*2 && keys >= 1 {
			break
		}
		if time.Now().After(deadline) {
			said, _ := os.ReadFile(logPath)
			frames, keys := observer.frameCount()
			var tracks []string
			if listed, err := env.control.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room}); err == nil {
				for _, p := range listed.GetParticipants() {
					for _, track := range p.GetTracks() {
						tracks = append(tracks, fmt.Sprintf("%s:%s:%s:%dx%d", p.GetIdentity(), track.GetSource(), track.GetMimeType(), track.GetWidth(), track.GetHeight()))
					}
				}
			}
			observer.mu.Lock()
			state := fmt.Sprintf("subscribed %d video and %d audio tracks; video packets %d (unreadable %d, broken frames %d, padding %d), audio packets %d",
				observer.subscribedV, observer.subscribedA, observer.video.Packets, observer.video.Unknown, observer.video.Broken, observer.video.Padding, observer.audioPackets)
			observer.mu.Unlock()
			gateway := "unread"
			if listed, err := ingress.client.ListIngress(ctx, &livekit.ListIngressRequest{RoomName: room}); err == nil {
				gateway = ""
				for _, item := range listed.GetItems() {
					gateway += fmt.Sprintf("[status %s, error %q, tracks %d]", item.GetState().GetStatus(), item.GetState().GetError(), len(item.GetState().GetTracks()))
				}
			}
			// A gateway that reports BUFFERING with no tracks while the publisher says it
			// is connected took the publisher's media and published nothing: that is the
			// gateway, not this proof. It is what the existing local gateway did on the
			// day the proof ran, to two different publishers.
			t.Fatalf("no synthetic video crossed the WHIP gateway: the ordinary participant holds %d frames (%d key), %s; tracks in the room: %v; the gateway: %s; the publisher said: %q", frames, keys, state, tracks, gateway, string(said))
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)

	// Baseline: the ordinary participant alone with the source, no still taken.
	baselineFrom := time.Now()
	t.Logf("baseline: %d seconds with no still taken", cfg.BaselineSeconds)
	select {
	case <-time.After(time.Duration(cfg.BaselineSeconds) * time.Second):
	case <-ctx.Done():
		t.Fatal("the proof ran out of time")
	}
	baselineTo := time.Now()
	// Goroutines are counted before the stills, five seconds after the last one and
	// again twenty seconds later, with a profile kept each time where an output
	// directory is named: a connection that leaves something running shows as a
	// count that grows with the stills and does not drain.
	goroutines := func(name string) int {
		runtime.GC()
		if out != "" {
			if file, err := os.Create(filepath.Join(out, name)); err == nil {
				_ = pprof.Lookup("goroutine").WriteTo(file, 1)
				file.Close()
			}
		}
		return runtime.NumGoroutine()
	}
	report.Visibility.GoroutinesBefore = goroutines("goroutines-before-stills.txt")

	var captures []stillProofCapture
	take := func(phase string) stillProofCapture {
		index := len(captures) + 1
		c, picture := env.capture(ctx, room, source, fmt.Sprintf("still-proof-hidden-%03d", index))
		c.Index, c.Phase = index, phase
		captures = append(captures, c)
		if c.Error != "" {
			if c.undecodable != nil {
				// The media server forwards one key frame to every subscriber, so the
				// ordinary participant holds the same frame: say how the two differ.
				time.Sleep(300 * time.Millisecond)
				observer.mu.Lock()
				var twin *stillProofFrame
				for i := len(observer.frames) - 1; i >= 0 && twin == nil; i-- {
					if f := &observer.frames[i]; f.Key && f.Data != nil && f.DoneAt.Sub(c.heldAt).Abs() < 250*time.Millisecond {
						twin = f
					}
				}
				if twin == nil {
					c.DecodeDetail += "; the ordinary participant held no key frame from that moment"
				} else {
					same := 0
					for same < min(len(twin.Data), len(c.undecodable)) && twin.Data[same] == c.undecodable[same] {
						same++
					}
					_, twinErr := stillProofDecode(twin.Data)
					c.DecodeDetail += fmt.Sprintf("; the ordinary participant's copy is %d bytes in %d packets and decodes: %v; the two agree for their first %d bytes", len(twin.Data), twin.Packets, twinErr == nil, same)
					if out != "" {
						_ = os.WriteFile(filepath.Join(out, fmt.Sprintf("still-%03d-as-the-ordinary-participant-received-it.vp8", index)), twin.Data, 0o600)
					}
				}
				observer.mu.Unlock()
				captures[len(captures)-1] = c
				if out != "" {
					_ = os.WriteFile(filepath.Join(out, fmt.Sprintf("still-%03d-undecodable.vp8", index)), c.undecodable, 0o600)
				}
			}
			t.Errorf("still %d (%s) failed at %s %s", index, phase, c.Error, c.DecodeDetail)
			return c
		}
		if out != "" && picture != nil && (index <= 3 || index%8 == 0) {
			_ = os.WriteFile(filepath.Join(out, fmt.Sprintf("still-%03d-%s.jpg", index, phase)), picture, 0o600)
		}
		t.Logf("still %2d %-6s connected %6.0f ms, subscribed %6.0f ms, key frame held %6.0f ms, jpeg %6.0f ms, gone %6.0f ms; key frame %6d B, received %6d B, jpeg %5d B (%dx%d)",
			index, phase, c.ConnectedMs, c.SubscribedMs, c.KeyHeldMs, c.JPEGReadyMs, c.GoneMs, c.KeyFrameBytes, c.TotalBytes, c.JPEGBytes, c.JPEGWidth, c.JPEGHeight)
		return c
	}

	// Single captures, each started cold after an idle gap of three to seven seconds,
	// so they land anywhere in the encoder's own key frame cycle.
	random := rand.New(rand.NewSource(cfg.Seed))
	singlesFrom := time.Now()
	for i := 0; i < cfg.Singles; i++ {
		take("single")
		time.Sleep(3*time.Second + time.Duration(random.Intn(4000))*time.Millisecond)
	}
	singlesTo := time.Now()

	// The paced run: one still every interval, on the clock, for the whole period.
	pacedFrom := time.Now()
	overruns := 0
	for i := 0; i < cfg.PacedSeconds/max(1, cfg.IntervalSeconds); i++ {
		due := pacedFrom.Add(time.Duration(i*cfg.IntervalSeconds) * time.Second)
		if wait := time.Until(due); wait > 0 {
			time.Sleep(wait)
		} else if wait < -50*time.Millisecond {
			overruns++
		}
		take("paced")
	}
	pacedTo := pacedFrom.Add(time.Duration(cfg.PacedSeconds) * time.Second)
	if wait := time.Until(pacedTo); wait > 0 {
		time.Sleep(wait)
	}
	if overruns != 0 {
		t.Errorf("%d stills of the paced run started late", overruns)
	}
	time.Sleep(5 * time.Second)
	report.Visibility.GoroutinesAfter = goroutines("goroutines-after-stills.txt")
	report.Visibility.GoroutinesSettled = report.Visibility.GoroutinesAfter
	if cfg.Sessions == 1 {
		time.Sleep(20 * time.Second)
		report.Visibility.GoroutinesSettled = goroutines("goroutines-settled.txt")
	}

	// A visible control: an ordinary participant comes and goes, and the instrument
	// must see it. Without this, seeing nothing for the hidden connection proves little.
	if err := env.visibleControl(room, observer); err != nil {
		t.Error(err)
	}

	// Who is still in the room, by the media server's own list.
	people, err := env.identities(ctx, room)
	if err != nil {
		t.Error("the room could not be listed at the end")
	}
	for _, identity := range people {
		if identity != source && identity != "still-proof-observer" {
			report.Visibility.LeftBehind = append(report.Visibility.LeftBehind, identity)
		}
	}

	// ---- What the ordinary participant received.
	observer.mu.Lock()
	frames := slices.Clone(observer.frames)
	v := &report.Visibility
	v.ObserverJoinedSeen, v.ObserverLeftSeen = slices.Clone(observer.joined), slices.Clone(observer.left)
	v.TracksUnsubscribed, v.TracksMuted, v.TracksUnpublished = observer.unsubscribed, observer.muted, observer.unpublished
	v.Reconnecting, v.Disconnected = observer.reconnecting, observer.disconnected
	v.VideoPackets, v.VideoMissingPackets, v.VideoOutOfOrder = observer.video.Packets, observer.video.Missing, observer.video.OutOfOrder
	v.VideoBrokenFrames, v.VideoPaddingPackets, v.AudioPackets = observer.video.Broken, observer.video.Padding, observer.audioPackets
	if observer.ivf != nil {
		_ = observer.ivf.Close()
		observer.ivf = nil
	}
	observer.mu.Unlock()
	// Every key frame the gateway produced during the run, not only the ones a still
	// happened to take, goes through the pure-Go decoder.
	for i := range frames {
		if f := &frames[i]; f.Key && f.Data != nil {
			if _, err := stillProofDecode(f.Data); err != nil {
				v.KeyFramesRefused++
				t.Errorf("the pure-Go decoder refused a key frame the ordinary participant received: %v: %s", err, stillProofDescribe(f))
			} else {
				v.KeyFramesDecoded++
			}
		}
	}

	var keyTimes []time.Time
	for _, f := range frames {
		if f.Key {
			keyTimes = append(keyTimes, f.FirstAt)
		}
	}
	var lastBaselineKey time.Time
	for _, at := range keyTimes {
		if at.After(baselineFrom) && at.Before(baselineTo) {
			if !lastBaselineKey.IsZero() {
				v.NaturalKeyIntervalsSec = append(v.NaturalKeyIntervalsSec, math.Round(at.Sub(lastBaselineKey).Seconds()*100)/100)
			}
			lastBaselineKey = at
		}
	}
	hidden := map[string]string{}
	for _, c := range captures {
		hidden[c.Identity] = c.SID
	}
	tapFrames, _, _ := env.tap.log(observer.pass).snapshot()
	sent := stillProofSentTo(tapFrames, hidden)
	v.UpdatesByIdentity, v.MessagesByKind, v.HiddenMentions = sent.UpdatesByIdentity, sent.MessagesByKind, sent.Mentions
	v.RoomUpdates, v.RoomParticipantCounts = sent.RoomUpdates, sent.RoomCounts
	for i := range captures {
		c := &captures[i]
		c.ObserverKeyAfterSubscribeMs = -1
		if c.Error != "" {
			continue
		}
		for _, at := range keyTimes {
			if !at.Before(c.subscribeSentAt.Add(-20 * time.Millisecond)) {
				c.ObserverKeyAfterSubscribeMs = stillProofMs(c.subscribeSentAt, at)
				break
			}
		}
		for _, at := range sent.UpdateTimes {
			if !at.Before(c.Start) && !at.After(c.goneAt.Add(500*time.Millisecond)) {
				c.ObserverUpdatesInWindow++
			}
		}
		if c.ServerHidden {
			v.HiddenListedWhileUp++
		}
	}
	v.ControlJoinSeen = slices.Contains(v.ObserverJoinedSeen, "still-proof-visible-control") && v.UpdatesByIdentity["still-proof-visible-control"] > 0
	v.ControlLeaveSeen = slices.Contains(v.ObserverLeftSeen, "still-proof-visible-control")

	// How old each picture was. The publisher's block is at int(elapsed*50) modulo
	// width-90, so the picture's own clock is known modulo that period, and the delay
	// through the publisher's encoder, the gateway and the media server is far inside
	// one period.
	if started, ok := stillProofSourceStarted(logPath); ok && cfg.Input == "" {
		period := float64(cfg.Width-90) / 50
		for i := range captures {
			if c := &captures[i]; c.Error == "" && c.PatternOK {
				c.PictureAgeMs = math.Round(math.Mod(math.Mod(c.heldAt.Sub(started).Seconds()-float64(c.BlockX)/50, period)+period, period) * 1000)
			}
		}
	}
	report.Captures = captures
	report.Summaries = []stillProofSummary{stillProofSummarize("single", captures, cfg.Width), stillProofSummarize("paced", captures, cfg.Width)}
	report.Windows = []stillProofWindow{
		stillProofWindowOf("baseline, no still taken", frames, baselineFrom, baselineTo, cfg.FPS),
		stillProofWindowOf("single captures", frames, singlesFrom, singlesTo, cfg.FPS),
		stillProofWindowOf(fmt.Sprintf("paced run, one still every %d s", cfg.IntervalSeconds), frames, pacedFrom, pacedTo, cfg.FPS),
	}

	// ---- The verdict, against the design's own criteria.
	for _, s := range report.Summaries {
		t.Logf("%s: %d stills, %d failed; start to key frame held median %.0f ms, worst %.0f ms (lowest %.0f); over two seconds: %d",
			s.Phase, s.Captures, s.Failed, s.KeyHeldMs[0], s.KeyHeldMs[2], s.KeyHeldMs[1], s.OverBound)
		t.Logf("%s: received per still median %.0f B, worst %.0f B (key frame median %.0f B); jpeg median %.0f B, worst %.0f B; full frame jpeg median %.0f B",
			s.Phase, s.TotalBytes[0], s.TotalBytes[2], s.KeyFrameBytes[0], s.JPEGBytes[0], s.JPEGBytes[2], s.FullJPEGBytes[0])
		t.Logf("%s: the ordinary participant saw a key frame a median of %.0f ms after each subscription (worst %.0f); within one second for %d of %d; first frame was the key frame for %d; pattern recognised in %d; freshness deviation median %.0f ms, worst %.0f ms",
			s.Phase, s.ObserverKeyMs[0], s.ObserverKeyMs[2], s.ForcedKeyFrames, s.Captures-s.Failed, s.FirstFrameWasKey, s.PatternOK, s.FreshnessMedianMs, s.FreshnessWorstMs)
		if s.Captures == 0 {
			continue
		}
		if s.Failed != 0 {
			t.Errorf("%s: %d stills failed", s.Phase, s.Failed)
		}
		if s.KeyHeldMs[0] > float64(stillProofKeyFrameBound.Milliseconds()) {
			t.Errorf("%s: the median still took %.0f ms to hold a key frame; the design's bound is about two seconds", s.Phase, s.KeyHeldMs[0])
		}
		if s.OverBound != 0 {
			t.Errorf("%s: %d stills took more than two seconds to hold a key frame", s.Phase, s.OverBound)
		}
		if cfg.Input == "" && s.PatternOK != s.Captures-s.Failed {
			t.Errorf("%s: %d decoded pictures were not the synthetic pattern", s.Phase, s.Captures-s.Failed-s.PatternOK)
		}
	}
	for _, w := range report.Windows {
		t.Logf("ordinary participant, %s: %.1f s, %d frames (%.2f a second), %d key frames, %.0f kbps; frame gap median %.1f ms, p99 %.1f ms, worst %.1f ms; skipped timestamps %d",
			w.Label, w.Seconds, w.Frames, w.FramesPerSecond, w.KeyFrames, w.Kbps, w.MedianGapMs, w.P99GapMs, w.MaxGapMs, w.SkippedTimestamps)
	}
	t.Logf("ordinary participant: SDK joins %v, leaves %v; participant updates by identity %v; messages by kind %v; messages naming a hidden connection %d",
		v.ObserverJoinedSeen, v.ObserverLeftSeen, v.UpdatesByIdentity, v.MessagesByKind, v.HiddenMentions)
	t.Logf("ordinary participant: video packets %d, missing %d, out of order %d, broken frames %d; tracks unsubscribed %d, muted %d, unpublished %d; reconnecting %d; key frames decoded in pure Go %d, refused %d",
		v.VideoPackets, v.VideoMissingPackets, v.VideoOutOfOrder, v.VideoBrokenFrames, v.TracksUnsubscribed, v.TracksMuted, v.TracksUnpublished, v.Reconnecting, v.KeyFramesDecoded, v.KeyFramesRefused)
	t.Logf("baseline key frame intervals (seconds): %v; goroutines before %d, five seconds after the stills %d, twenty seconds later %d; left behind %v",
		v.NaturalKeyIntervalsSec, v.GoroutinesBefore, v.GoroutinesAfter, v.GoroutinesSettled, v.LeftBehind)

	if v.HiddenMentions != 0 {
		t.Errorf("the ordinary participant was sent %d messages naming a hidden connection", v.HiddenMentions)
	}
	for _, identity := range append(slices.Clone(v.ObserverJoinedSeen), v.ObserverLeftSeen...) {
		if strings.HasPrefix(identity, "still-proof-hidden") {
			t.Errorf("the ordinary participant saw %s come or go", identity)
		}
	}
	if !v.ControlJoinSeen || !v.ControlLeaveSeen {
		t.Error("the visible control participant was not seen to come and go: the instrument cannot be trusted")
	}
	if !slices.Contains(v.ObserverJoinedSeen, source) {
		t.Error("the ordinary participant never saw the source arrive")
	}
	if len(v.LeftBehind) != 0 {
		t.Errorf("connections were left behind: %v", v.LeftBehind)
	}
	if v.VideoMissingPackets != 0 || v.VideoBrokenFrames != 0 || v.TracksUnsubscribed != 0 || v.Reconnecting != 0 || v.Disconnected != 0 {
		t.Error("the ordinary participant's video was interrupted during the run")
	}
	for _, c := range captures {
		if c.Error != "" {
			continue
		}
		if c.TracksSubscribed != 1 || c.VideoTracksSubscribed != 1 || c.AudioTracksSubscribed != 0 {
			t.Errorf("still %d subscribed to %d tracks (%d audio); it must be the one video track", c.Index, c.TracksSubscribed, c.AudioTracksSubscribed)
		}
		if !c.ServerHidden || !c.ServerCanSubscribe || c.ServerCanPublish || c.ServerCanPublishData || c.ServerTracks != 0 {
			t.Errorf("still %d: the media server did not hold the connection to hidden and receive-only", c.Index)
		}
	}
}

// ---------------------------------------------------------------------------------
// Three probes beside the measured run. None of them needs a source.

type stillProofPresenceResult struct {
	Connections       int            `json:"hiddenConnections"`
	ServerHidden      int            `json:"markedHiddenByTheMediaServer"`
	ListedWhileUp     int            `json:"listedByRoomServiceWhileConnected"`
	ObserverJoined    []string       `json:"observerSdkJoined"`
	ObserverLeft      []string       `json:"observerSdkLeft"`
	UpdatesByIdentity map[string]int `json:"observerParticipantUpdatesByIdentity"`
	MessagesByKind    map[string]int `json:"observerSignalMessagesByKind"`
	HiddenMentions    int            `json:"observerMessagesNamingAHiddenConnection"`
	ControlJoinSeen   bool           `json:"controlVisibleJoinSeen"`
	ControlLeaveSeen  bool           `json:"controlVisibleLeaveSeen"`
	LeftBehind        []string       `json:"identitiesLeftBehind"`
	// Each is median, lowest, highest, in milliseconds.
	JoinMs [3]float64 `json:"joinMs"`
	GoneMs [3]float64 `json:"goneAfterLeavingMs"`
}

// stillProofPresence is the visibility question on its own: ten hidden connections
// come and go in a room where an ordinary participant sits, and that participant must
// be told of none of them, while it is told of an ordinary one that does the same.
func stillProofPresence(ctx context.Context, t *testing.T, env *stillProofEnv, report *stillProofReport) {
	room := fmt.Sprintf("callkey-still-proof-presence-%d", time.Now().UnixNano())
	env.createRoom(ctx, t, room, 4)
	observer := &stillProofObserver{}
	var err error
	observer.room, observer.pass, err = env.connect(callrules.KindPerson, room, "still-proof-observer", observer.callbacks(), true)
	if err != nil {
		t.Fatal("the ordinary participant could not connect")
	}
	defer observer.room.Disconnect()
	result := &stillProofPresenceResult{}
	report.Presence = result
	hidden := map[string]string{}
	var joins, gones []float64
	for i := 1; i <= 10; i++ {
		identity := fmt.Sprintf("still-proof-hidden-presence-%02d", i)
		start := time.Now()
		r, _, err := env.connect(callrules.KindSampler, room, identity, lksdk.NewRoomCallback(), false)
		if err != nil {
			t.Fatalf("hidden connection %d could not join", i)
		}
		joins = append(joins, stillProofMs(start, time.Now()))
		result.Connections++
		hidden[identity] = r.LocalParticipant.SID()
		if info, err := env.participant(ctx, room, identity); err == nil {
			result.ListedWhileUp++
			if info.GetPermission().GetHidden() {
				result.ServerHidden++
			}
		}
		time.Sleep(300 * time.Millisecond)
		left := time.Now()
		r.Disconnect()
		for deadline := left.Add(10 * time.Second); ; {
			people, err := env.identities(ctx, room)
			if err == nil && !slices.Contains(people, identity) {
				gones = append(gones, stillProofMs(left, time.Now()))
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("hidden connection %d was still listed ten seconds after leaving", i)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if err := env.visibleControl(room, observer); err != nil {
		t.Error(err)
	}
	if people, err := env.identities(ctx, room); err == nil {
		for _, identity := range people {
			if identity != "still-proof-observer" {
				result.LeftBehind = append(result.LeftBehind, identity)
			}
		}
	}
	observer.mu.Lock()
	result.ObserverJoined, result.ObserverLeft = slices.Clone(observer.joined), slices.Clone(observer.left)
	observer.mu.Unlock()
	frames, _, _ := env.tap.log(observer.pass).snapshot()
	sent := stillProofSentTo(frames, hidden)
	result.UpdatesByIdentity, result.MessagesByKind, result.HiddenMentions = sent.UpdatesByIdentity, sent.MessagesByKind, sent.Mentions
	result.ControlJoinSeen = slices.Contains(result.ObserverJoined, "still-proof-visible-control") && sent.UpdatesByIdentity["still-proof-visible-control"] > 0
	result.ControlLeaveSeen = slices.Contains(result.ObserverLeft, "still-proof-visible-control")
	a, b, c := stillProofSpread(joins)
	result.JoinMs = [3]float64{a, b, c}
	a, b, c = stillProofSpread(gones)
	result.GoneMs = [3]float64{a, b, c}
	t.Logf("presence: %d hidden connections came and went (join median %.0f ms, gone %.0f ms after leaving); the media server marked %d hidden and its room service listed %d while they were up",
		result.Connections, result.JoinMs[0], result.GoneMs[0], result.ServerHidden, result.ListedWhileUp)
	t.Logf("presence: the ordinary participant's SDK saw joins %v and leaves %v; participant updates by identity %v; messages by kind %v; messages naming a hidden connection %d",
		result.ObserverJoined, result.ObserverLeft, result.UpdatesByIdentity, result.MessagesByKind, result.HiddenMentions)
	if result.HiddenMentions != 0 {
		t.Errorf("the ordinary participant was sent %d messages naming a hidden connection", result.HiddenMentions)
	}
	for _, identity := range append(slices.Clone(result.ObserverJoined), result.ObserverLeft...) {
		if strings.HasPrefix(identity, "still-proof-hidden") {
			t.Errorf("the ordinary participant saw %s come or go", identity)
		}
	}
	if !result.ControlJoinSeen || !result.ControlLeaveSeen {
		t.Error("the visible control participant was not seen to come and go: the instrument cannot be trusted")
	}
	if result.ServerHidden != result.Connections {
		t.Errorf("the media server marked %d of %d connections hidden", result.ServerHidden, result.Connections)
	}
	if len(result.LeftBehind) != 0 {
		t.Errorf("connections were left behind: %v", result.LeftBehind)
	}
}

// stillProofReceiveOnly checks the pass at work rather than as written: a hidden
// connection that tries to publish a track or a data message gets neither to an
// ordinary participant, and an ordinary participant doing the same does.
func stillProofReceiveOnly(ctx context.Context, t *testing.T, env *stillProofEnv, report *stillProofReport) {
	room := fmt.Sprintf("callkey-still-proof-only-%d", time.Now().UnixNano())
	env.createRoom(ctx, t, room, 4)
	witness := &stillProofObserver{}
	var err error
	witness.room, witness.pass, err = env.connect(callrules.KindPerson, room, "still-proof-witness", witness.callbacks(), true)
	if err != nil {
		t.Fatal("the witness could not connect")
	}
	defer witness.room.Disconnect()
	add := func(name, outcome, detail string) {
		report.Probes = append(report.Probes, stillProofProbe{Name: name, Outcome: outcome, Detail: detail})
		t.Logf("probe %s: %s %s", name, outcome, detail)
	}
	// One synthetic 16x16 black VP8 key frame (the permissions fixture's).
	black, _ := hex.DecodeString("1002009d012a100010000047088585888584880202000c0d6000feffab5080")
	try := func(kind callrules.SeatKind, identity string, expected bool) (trackErr, dataErr error) {
		r, _, err := env.connect(kind, room, identity, lksdk.NewRoomCallback(), false)
		if err != nil {
			t.Fatalf("%s could not connect", identity)
		}
		defer r.Disconnect()
		track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, identity+"-video", identity)
		if err != nil {
			t.Fatal("the probe track could not be made")
		}
		if _, trackErr = r.LocalParticipant.PublishTrack(track, &lksdk.TrackPublicationOptions{Source: livekit.TrackSource_CAMERA, Name: "still proof probe"}); trackErr == nil {
			for i := 0; i < 10; i++ {
				_ = track.WriteSample(media.Sample{Data: black, Duration: 100 * time.Millisecond})
				time.Sleep(100 * time.Millisecond)
			}
		}
		dataErr = r.LocalParticipant.PublishDataPacket(lksdk.UserData([]byte("still proof probe")), lksdk.WithDataPublishTopic(identity), lksdk.WithDataPublishReliable(true))
		// Where the publication is expected to arrive, wait for the witness to see it
		// rather than a fixed time: a loaded machine delivers late, not never.
		for deadline := time.Now().Add(10 * time.Second); expected && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			witness.mu.Lock()
			arrived := witness.published+witness.subscribedV > 0 && slices.Contains(witness.data, identity)
			witness.mu.Unlock()
			if arrived {
				break
			}
		}
		if !expected {
			time.Sleep(1500 * time.Millisecond)
		}
		return trackErr, dataErr
	}
	trackErr, dataErr := try(callrules.KindSampler, "still-proof-hidden-publisher", false)
	// The witness sees a publication either as a track published by somebody already
	// in the room or, when the arrival and the track reach it in one update, as a
	// track it was subscribed to. Either counts.
	witness.mu.Lock()
	hiddenTracks, hiddenData := witness.published+witness.subscribedV, slices.Contains(witness.data, "still-proof-hidden-publisher")
	witness.mu.Unlock()
	add("hidden connection publishes a track", map[bool]string{true: "refused", false: "ACCEPTED"}[trackErr != nil && hiddenTracks == 0], fmt.Sprintf("publish error: %v; tracks the witness saw published or received: %d", trackErr, hiddenTracks))
	add("hidden connection publishes data", map[bool]string{true: "not delivered", false: "DELIVERED"}[!hiddenData], fmt.Sprintf("publish error: %v", dataErr))
	if trackErr == nil || hiddenTracks != 0 {
		t.Error("a hidden receive-only connection published a track")
	}
	if hiddenData {
		t.Error("a hidden receive-only connection delivered a data message")
	}
	trackErr, dataErr = try(callrules.KindPerson, "still-proof-ordinary-publisher", true)
	witness.mu.Lock()
	ordinaryTracks, ordinaryData := witness.published+witness.subscribedV-hiddenTracks, slices.Contains(witness.data, "still-proof-ordinary-publisher")
	witness.mu.Unlock()
	add("control: ordinary participant publishes a track", map[bool]string{true: "accepted", false: "refused"}[trackErr == nil && ordinaryTracks > 0], fmt.Sprintf("publish error: %v; tracks the witness saw published or received: %d", trackErr, ordinaryTracks))
	add("control: ordinary participant publishes data", map[bool]string{true: "delivered", false: "not delivered"}[ordinaryData], fmt.Sprintf("publish error: %v", dataErr))
	if trackErr != nil || ordinaryTracks == 0 {
		t.Error("the control could not publish a track, so the hidden connection's refusal proves nothing")
	}
}

// stillProofRoomCap answers one question for the design's section 12, which gives the
// hidden connection a place in the room's connection cap: does the media server count
// a hidden connection against a room's participant limit?
func stillProofRoomCap(ctx context.Context, t *testing.T, env *stillProofEnv, report *stillProofReport) {
	add := func(name, outcome, detail string) {
		report.Probes = append(report.Probes, stillProofProbe{Name: name, Outcome: outcome, Detail: detail})
		t.Logf("probe %s: %s %s", name, outcome, detail)
	}
	outcome := func(err error) string {
		if err != nil {
			return "refused"
		}
		return "admitted"
	}
	// A full room of one ordinary participant, then the hidden connection.
	full := fmt.Sprintf("callkey-still-proof-cap-a-%d", time.Now().UnixNano())
	env.createRoom(ctx, t, full, 1)
	person, _, err := env.connect(callrules.KindPerson, full, "still-proof-cap-person", lksdk.NewRoomCallback(), false)
	if err != nil {
		t.Fatal("the ordinary participant could not fill the room")
	}
	hidden, _, hiddenErr := env.connect(callrules.KindSampler, full, "still-proof-cap-hidden", lksdk.NewRoomCallback(), false)
	add("hidden connection joins a room already at its participant limit", outcome(hiddenErr), "")
	if hidden != nil {
		hidden.Disconnect()
	}
	person.Disconnect()
	// A room of one holding only the hidden connection, then an ordinary participant.
	taken := fmt.Sprintf("callkey-still-proof-cap-b-%d", time.Now().UnixNano())
	env.createRoom(ctx, t, taken, 1)
	hidden, _, err = env.connect(callrules.KindSampler, taken, "still-proof-cap-hidden", lksdk.NewRoomCallback(), false)
	if err != nil {
		t.Fatal("the hidden connection could not join an empty room")
	}
	// The media server refreshes a room's own count every five seconds, so wait for
	// one refresh before reading it.
	time.Sleep(6 * time.Second)
	rooms, err := env.control.ListRooms(ctx, &livekit.ListRoomsRequest{Names: []string{taken}})
	count := "unknown"
	if err == nil && len(rooms.GetRooms()) == 1 {
		count = strconv.Itoa(int(rooms.GetRooms()[0].GetNumParticipants()))
	}
	listed, _ := env.identities(ctx, taken)
	person, _, personErr := env.connect(callrules.KindPerson, taken, "still-proof-cap-person", lksdk.NewRoomCallback(), false)
	add("ordinary participant joins a room of one that holds only a hidden connection", outcome(personErr),
		fmt.Sprintf("with only the hidden connection in it, the room reported %s participants and the room service listed %d", count, len(listed)))
	if person != nil {
		person.Disconnect()
	}
	hidden.Disconnect()
}
