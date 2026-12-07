// Command memql-call-worker-bridge is a private stdio adapter for a trusted
// media processor. It exposes three typed SDK operations, never a query proxy.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sync"
	"syscall"
	"time"
)

const maxRequestBytes = 64 * 1024
const maxResponseBytes = 512 * 1024
const operationTimeout = 10 * time.Second

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type request struct {
	ID        string         `json:"id"`
	Action    string         `json:"action"`
	SiteID    string         `json:"siteId"`
	RoomID    string         `json:"roomId"`
	LeaseID   string         `json:"leaseId,omitempty"`
	Reset     *bool          `json:"reset,omitempty"`
	MaxTracks *int           `json:"maxTracks,omitempty"`
	Revision  *int64         `json:"revision,omitempty"`
	Event     map[string]any `json:"event,omitempty"`
}

type response struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

type operation func(context.Context, request) (any, error)

// A closed envelope rejects duplicates and unknown members before any SDK call.
// Event fields remain native-owned: this adapter cannot grant policy authority.
func parseRequest(line []byte) (request, error) {
	var out request
	if len(line) == 0 || len(line) > maxRequestBytes {
		return out, errors.New("invalid_request")
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return out, errors.New("invalid_request")
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return out, errors.New("invalid_request")
		}
		seen[name] = true
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return out, errors.New("invalid_request")
		}
	}
	if _, err = decoder.Token(); err != nil {
		return out, errors.New("invalid_request")
	}
	decoder = json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err = decoder.Decode(&out); err != nil {
		return request{}, errors.New("invalid_request")
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF || !identifier.MatchString(out.ID) || !identifier.MatchString(out.SiteID) || out.LeaseID != "" && !identifier.MatchString(out.LeaseID) {
		return request{}, errors.New("invalid_request")
	}
	if out.Action != "rooms" && !identifier.MatchString(out.RoomID) {
		return request{}, errors.New("invalid_request")
	}
	switch out.Action {
	case "rooms":
		if seen["roomId"] || seen["leaseId"] || seen["reset"] || seen["maxTracks"] || seen["revision"] || seen["event"] {
			return request{}, errors.New("invalid_request")
		}
	case "lease":
		if seen["revision"] || seen["event"] || seen["reset"] && out.Reset == nil || seen["maxTracks"] && (out.MaxTracks == nil || *out.MaxTracks < 0 || *out.MaxTracks > 300) {
			return request{}, errors.New("invalid_request")
		}
	case "publish":
		if out.LeaseID == "" || out.Revision == nil || *out.Revision < 1 || *out.Revision > 9007199254740991 || len(out.Event) == 0 || seen["reset"] || seen["maxTracks"] {
			return request{}, errors.New("invalid_request")
		}
	default:
		return request{}, errors.New("invalid_request")
	}
	return out, nil
}

func writeResponse(w io.Writer, reply response) error {
	data, err := json.Marshal(reply)
	if err != nil || len(data) > maxResponseBytes {
		data, _ = json.Marshal(response{ID: reply.ID, Error: "response_too_large"})
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func serve(ctx context.Context, in io.Reader, out io.Writer, invoke operation) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), maxRequestBytes+2)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req, err := parseRequest(scanner.Bytes())
		if err != nil {
			if err = writeResponse(out, response{Error: "invalid_request"}); err != nil {
				return err
			}
			continue
		}
		bounded, cancel := context.WithTimeout(ctx, operationTimeout)
		result, err := invoke(bounded, req)
		deadline := errors.Is(bounded.Err(), context.DeadlineExceeded)
		cancel()
		reply := response{ID: req.ID, OK: err == nil && !deadline, Result: result}
		if err != nil || deadline {
			reply.Result = nil
			reply.Error = "request_failed"
			if deadline || errors.Is(err, context.DeadlineExceeded) {
				reply.Error = "deadline_exceeded"
			}
		}
		if err = writeResponse(out, reply); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		_ = writeResponse(out, response{Error: "invalid_request"})
		return errors.New("input_closed")
	}
	return nil
}

func run() int {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "This adapter accepts configuration through environment variables and requests through stdin.")
		return 2
	}
	cfg, err := configuration(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Invalid worker bridge configuration; check endpoint, operator credential and certificate settings.")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	invoke, closeConnection, final, err := connect(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Worker bridge connection failed; verify the configured service and credential.")
		return 1
	}
	// The SDK redials a dropped stream; when its budget is spent (a revoked or expired
	// credential never gets back in) the connection is FINISHED and this process ends at
	// once with a non-zero status so its supervisor restarts it, instead of answering
	// request_failed for ever. It ends the process directly because closing os.Stdin does not
	// wake a read blocked on a pipe: with stdin idle the loss would otherwise go unnoticed
	// until the next request, answered with a stray line. Nothing is written to stdout.
	// Tested through a real idle pipe: TestBridgeProcessExitsOnLossWithIdleStdin.
	stopWatching := watchLoss(ctx, final)
	defer closeConnection()
	defer stopWatching()
	// Cancellation (SIGINT/SIGTERM) closes stdin, which ends a read on a file or a tty but does
	// NOT wake a read blocked on an idle pipe; so after a short grace the process ends itself
	// (interruptOnCancel), whatever stdin is doing. A lost connection does not rely on this:
	// watchLoss above ends the process on its own. The SDK owns cancellation of an in-flight
	// RPC. The caller restarts after failure, without replaying results.
	interruptRead := interruptOnCancel(ctx)
	defer interruptRead()
	err = serve(ctx, os.Stdin, os.Stdout, invoke)
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "Worker bridge input or output closed unexpectedly.")
		return 1
	}
	return 0
}

// stdinGrace is how long a cancelled bridge gives the serve loop to finish by itself (a read on
// a file or a tty returns once stdin is closed) before the process ends. A variable so a test
// can shorten it.
var stdinGrace = 2 * time.Second

// interruptOnCancel closes stdin when ctx is cancelled and, if the process is still running
// stdinGrace later, ends it with status 0 through exitProcess: closing stdin does not wake a
// read blocked on an idle pipe, so SIGTERM with nothing to read used to leave the bridge
// running until the next line arrived (final review M10). Status 0 is the clean end the
// loop's own return gives, since a signal is the supervisor's request and no failure. The
// returned stop disarms it. Tested through a real idle pipe and a real SIGTERM:
// TestBridgeProcessEndsOnSIGTERMWithIdleStdin.
func interruptOnCancel(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		_ = os.Stdin.Close()
		time.Sleep(stdinGrace)
		exitProcess(0)
	})
}

// exitProcess ends the process on a lost connection. It is a variable only as a seam; no
// test replaces it: TestBridgeProcessExitsOnLossWithIdleStdin runs a child process through the
// real os.Exit and checks the exit status.
var exitProcess = os.Exit

// watchLoss ends the process (status 1, one line on stderr) when final closes before the
// returned stop is called.
func watchLoss(ctx context.Context, final <-chan struct{}) (stop func()) {
	return superviseConnection(ctx, final, func() {
		fmt.Fprintln(os.Stderr, "Worker bridge connection ended after its reconnect budget; check the credential and the service.")
		exitProcess(1)
	})
}

// superviseConnection calls onLost once if final closes before the returned stop is called
// (stop is called before the bridge closes the connection itself, whose own close also closes
// final and is not a loss).
func superviseConnection(ctx context.Context, final <-chan struct{}, onLost func()) (stop func()) {
	stopped := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-final:
			select {
			case <-stopped:
			default:
				onLost()
			}
		case <-stopped:
		case <-ctx.Done():
		}
	}()
	return func() { once.Do(func() { close(stopped) }) }
}

func main() { os.Exit(run()) }
