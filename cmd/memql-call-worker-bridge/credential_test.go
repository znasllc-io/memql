package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/sdk/go/client"
)

const workerToken = "mql_cwk_0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"

// helloServer answers a ClientHello and records the Authorization header of every stream. The
// first stream is dropped after its hello (a server roll or a mesh hop); later ones stay open.
type helloServer struct {
	memqlv1.UnimplementedMemqlServiceServer
	mu      sync.Mutex
	headers []string
}

func (s *helloServer) Stream(stream memqlv1.MemqlService_StreamServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	s.mu.Lock()
	s.headers = append(s.headers, md.Get("authorization")...)
	first := len(s.headers) == 1
	s.mu.Unlock()
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if err = stream.Send(&memqlv1.MemqlServerMessage{CorrelateTo: msg.GetMessageId(),
		Payload: &memqlv1.MemqlServerMessage_ServerHello{ServerHello: &memqlv1.ServerHello{NodeId: "n"}}}); err != nil {
		return err
	}
	if first {
		return nil
	}
	<-stream.Context().Done()
	return nil
}

func (s *helloServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.headers...)
}

func startHelloServer(t *testing.T) (*helloServer, string) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, hello := grpc.NewServer(), &helloServer{}
	memqlv1.RegisterMemqlServiceServer(server, hello)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return hello, "grpc://" + lis.Addr().String()
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestBridgeSendsTheCallsWorkerScheme(t *testing.T) {
	hello, endpoint := startHelloServer(t)
	cfg, err := configuration(env(map[string]string{"MEMQL_WORKER_ENDPOINT": endpoint, "MEMQL_WORKER_ALLOW_LOCAL": "1", "MEMQL_WORKER_CALLS_CREDENTIAL": workerToken}))
	require.NoError(t, err)
	require.Equal(t, "CallsWorker", cfg.AuthScheme)
	_, closeConn, _, err := connect(context.Background(), cfg)
	require.NoError(t, err)
	defer closeConn()
	require.Equal(t, []string{"CallsWorker " + workerToken}, hello.seen())

	// The operator token keeps the scheme it always had.
	op, err := configuration(env(map[string]string{"MEMQL_WORKER_ENDPOINT": endpoint, "MEMQL_WORKER_ALLOW_LOCAL": "1", "MEMQL_WORKER_OPERATOR_TOKEN": "operator-token"}))
	require.NoError(t, err)
	require.Empty(t, op.AuthScheme)
}

func TestBridgeRefusesBothCredentials(t *testing.T) {
	base := map[string]string{"MEMQL_WORKER_ENDPOINT": "https://api.example"}
	for name, extra := range map[string]map[string]string{
		"both":                     {"MEMQL_WORKER_CALLS_CREDENTIAL": workerToken, "MEMQL_WORKER_OPERATOR_TOKEN": "operator-token"},
		"neither":                  {},
		"a credential of no shape": {"MEMQL_WORKER_CALLS_CREDENTIAL": "not-a-worker-token"},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		_, err := configuration(env(m))
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), workerToken, name)
	}
}

func TestBridgeReconnectsAfterTheStreamDrops(t *testing.T) {
	hello, endpoint := startHelloServer(t)
	cfg, err := configuration(env(map[string]string{"MEMQL_WORKER_ENDPOINT": endpoint, "MEMQL_WORKER_ALLOW_LOCAL": "1", "MEMQL_WORKER_CALLS_CREDENTIAL": workerToken}))
	require.NoError(t, err)
	cfg.Reconnect = &client.ReconnectConfig{InitialDelay: 10 * time.Millisecond, MaxDelay: 50 * time.Millisecond, MaxAttempts: 20}
	_, closeConn, _, err := connect(context.Background(), cfg)
	require.NoError(t, err)
	defer closeConn()
	require.Eventually(t, func() bool { return len(hello.seen()) >= 2 }, 10*time.Second, 20*time.Millisecond, "the stream was not redialed")
	for _, h := range hello.seen() {
		require.Equal(t, "CallsWorker "+workerToken, h, "a redial changed the scheme or the credential")
	}
}

func TestBridgeExitsWhenTheConnectionIsFinished(t *testing.T) {
	final := make(chan struct{})
	lost := make(chan struct{}, 2)
	stop := superviseConnection(context.Background(), final, func() { lost <- struct{}{} })
	defer stop()
	select {
	case <-lost:
		t.Fatal("reported a loss before the connection finished")
	case <-time.After(30 * time.Millisecond):
	}
	close(final)
	select {
	case <-lost:
	case <-time.After(2 * time.Second):
		t.Fatal("a finished connection (redial budget spent) did not end the bridge")
	}

	// The bridge's own close finishes the connection too; that is no loss.
	final2 := make(chan struct{})
	stop2 := superviseConnection(context.Background(), final2, func() { lost <- struct{}{} })
	stop2()
	close(final2)
	select {
	case <-lost:
		t.Fatal("the bridge's own close was reported as a loss")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestHelperBridgeProcess is the child of TestBridgeProcessExitsOnLossWithIdleStdin: it wires
// the bridge's own loss watch (watchLoss, with the real exitProcess) to a connection with a
// short redial budget, then blocks reading stdin exactly as serve does.
func TestHelperBridgeProcess(t *testing.T) {
	endpoint := os.Getenv("BRIDGE_HELPER_ENDPOINT")
	if endpoint == "" {
		t.Skip("child process only")
	}
	cfg, err := configuration(env(map[string]string{"MEMQL_WORKER_ENDPOINT": endpoint, "MEMQL_WORKER_ALLOW_LOCAL": "1", "MEMQL_WORKER_CALLS_CREDENTIAL": workerToken}))
	if err != nil {
		os.Exit(2)
	}
	cfg.Reconnect = &client.ReconnectConfig{InitialDelay: 10 * time.Millisecond, MaxDelay: 20 * time.Millisecond, MaxAttempts: 3}
	invoke, closeConn, final, err := connect(context.Background(), cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper connect:", err)
		os.Exit(2)
	}
	defer closeConn()
	defer watchLoss(context.Background(), final)()
	// The parent drops the connection only once the handshake is complete: a server that
	// stopped between the hello it recorded and the hello it answered (a loaded machine)
	// failed this connect, which is not the loss this test is about.
	if ready := os.Getenv("BRIDGE_HELPER_READY"); ready != "" {
		_ = os.WriteFile(ready, []byte("ready"), 0o600)
	}
	_ = serve(context.Background(), os.Stdin, os.Stdout, invoke)
	os.Exit(3) // stdin ended: the loss did not end the process first
}

// A lost connection ends the real process with stdin idle (a pipe held open and silent), and
// writes nothing to stdout: closing os.Stdin would not have woken the blocked read.
func TestBridgeProcessExitsOnLossWithIdleStdin(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, hello := grpc.NewServer(), &helloServer{}
	memqlv1.RegisterMemqlServiceServer(server, hello)
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperBridgeProcess$")
	ready := filepath.Join(t.TempDir(), "ready")
	cmd.Env = append(os.Environ(), "BRIDGE_HELPER_ENDPOINT=grpc://"+lis.Addr().String(), "BRIDGE_HELPER_READY="+ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close() // held open and never written: the pipe stays idle
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() { _ = cmd.Process.Kill() }()

	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil && len(hello.seen()) >= 1 }, 10*time.Second, 20*time.Millisecond)
	server.Stop() // every redial now fails: the budget is spent

	select {
	case err := <-done:
		var exit *exec.ExitError
		require.True(t, errors.As(err, &exit), "expected a non-zero exit, got %v", err)
		require.Equal(t, 1, exit.ExitCode(), "stderr: %s", stderr.String())
	case <-time.After(30 * time.Second):
		t.Fatal("the bridge did not exit with its stdin idle")
	}
	require.Empty(t, stdout.String(), "a stray line was written")
	require.Contains(t, stderr.String(), "reconnect budget")
}

// TestHelperBridgeSignalProcess is the child of TestBridgeProcessEndsOnSIGTERMWithIdleStdin: the
// bridge's own signal wiring (signal.NotifyContext and interruptOnCancel, with the real
// exitProcess) over a stdin read that blocks on an idle pipe.
func TestHelperBridgeSignalProcess(t *testing.T) {
	ready := os.Getenv("BRIDGE_HELPER_SIGNAL_READY")
	if ready == "" {
		t.Skip("child process only")
	}
	stdinGrace = 200 * time.Millisecond
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer interruptOnCancel(ctx)()
	_ = os.WriteFile(ready, []byte("ready"), 0o600)
	_ = serve(ctx, os.Stdin, os.Stdout, nil)
	os.Exit(0)
}

// SIGTERM ends the real process with stdin idle (a pipe held open and silent) and writes
// nothing to stdout: closing os.Stdin alone does not wake the blocked read (final review M10).
func TestBridgeProcessEndsOnSIGTERMWithIdleStdin(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperBridgeSignalProcess$")
	ready := filepath.Join(t.TempDir(), "ready")
	cmd.Env = append(os.Environ(), "BRIDGE_HELPER_SIGNAL_READY="+ready)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close()
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() { _ = cmd.Process.Kill() }()
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 20*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // let the child reach its blocked read
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-done:
		require.NoError(t, err, "stderr: %s", stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("SIGTERM did not end the bridge with its stdin idle")
	}
	require.Empty(t, stdout.String())
}
