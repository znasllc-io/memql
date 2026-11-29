package memql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// fakeBoundaryRunner is a runner whose two steps are counted and answer what
// the test sets. tickAt is driven with a chosen clock, so no test waits for
// the runner's intervals.
type fakeBoundaryRunner struct {
	*ClientBoundaryRunner
	handOnCalls, passCalls int
	handOnErr, passErr     error
	passAnswer             bool
	// passOutcome, when set, is what the pass answers instead of passAnswer.
	passOutcome clientBoundaryOutcome
}

func newFakeBoundaryRunner(t *testing.T) *fakeBoundaryRunner {
	t.Helper()
	db := &bun.DB{}
	f := &fakeBoundaryRunner{}
	f.ClientBoundaryRunner = NewClientBoundaryRunner(&MemQLEngine{}, func() *bun.DB { return db }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.handOns = func(context.Context) (int, error) { f.handOnCalls++; return 0, f.handOnErr }
	f.pass = func(context.Context) (clientBoundaryOutcome, error) {
		f.passCalls++
		switch {
		case f.passOutcome != "":
			return f.passOutcome, f.passErr
		case f.passAnswer:
			return clientBoundaryDone, f.passErr
		}
		return clientBoundaryBusy, f.passErr
	}
	return f
}

func TestTheRunnerAsksThePassUntilItIsDoneAndTheHandOnsEveryTick(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	t0 := time.Now()
	f.passAnswer = true
	f.tickAt(context.Background(), t0)
	require.Equal(t, 1, f.passCalls)
	for i := 1; i <= 3; i++ {
		f.tickAt(context.Background(), t0.Add(time.Duration(i)*clientBoundaryInterval))
	}
	require.Equal(t, 1, f.passCalls, "a node that has seen the pass done does not ask again")
	require.Equal(t, 4, f.handOnCalls, "the hand-ons run on every tick")
}

func TestTheRunnerWaitsFiveMinutesForAClusterOwnerButKeepsWorkingHandOns(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	t0 := time.Now()
	f.tickAt(context.Background(), t0)
	f.tickAt(context.Background(), t0.Add(clientBoundaryInterval))
	f.tickAt(context.Background(), t0.Add(clientBoundaryOwnerWait-time.Second))
	require.Equal(t, 1, f.passCalls, "not done without an error is asked again only after five minutes")
	require.Equal(t, 3, f.handOnCalls)
	f.tickAt(context.Background(), t0.Add(clientBoundaryOwnerWait))
	require.Equal(t, 2, f.passCalls)
}

func TestTheRunnerBacksOffAMinuteAfterAFailure(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	t0 := time.Now()
	f.passErr = errors.New(`relation "client_boundary_state" does not exist`)
	f.handOnErr = errors.New("busy")
	f.tickAt(context.Background(), t0)
	f.tickAt(context.Background(), t0.Add(clientBoundaryInterval))
	require.Equal(t, 1, f.passCalls)
	require.Equal(t, 1, f.handOnCalls)
	f.passErr, f.handOnErr = nil, nil
	f.passAnswer = true
	f.tickAt(context.Background(), t0.Add(clientBoundaryBackoff))
	require.Equal(t, 2, f.passCalls)
	require.Equal(t, 2, f.handOnCalls)
}

func TestTheRunnerSkipsATickWithNoDatabase(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	f.provider = func() *bun.DB { return nil }
	f.tickAt(context.Background(), time.Now())
	require.Zero(t, f.handOnCalls)
	require.Zero(t, f.passCalls)
}

func TestTheRunnerReportsReadyAtOnceAndStopsWithItsContext(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	finished := make(chan error, 1)
	go func() { finished <- f.run(ctx, func() { close(started) }) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the runner did not report started before its first tick")
	}
	cancel()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the runner did not stop with its context")
	}
}

func TestTheRunnerSaysWhyItWaits(t *testing.T) {
	f := newFakeBoundaryRunner(t)
	var logs bytes.Buffer
	f.logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.passOutcome = clientBoundaryNoOwner
	t0 := time.Now()
	f.tickAt(context.Background(), t0)
	f.tickAt(context.Background(), t0.Add(clientBoundaryInterval))
	f.tickAt(context.Background(), t0.Add(clientBoundaryOwnerWait-time.Second))
	require.Equal(t, 1, strings.Count(logs.String(), "cluster has no owner"), "one line per five minutes: %s", logs.String())
	f.tickAt(context.Background(), t0.Add(clientBoundaryOwnerWait))
	require.Equal(t, 2, strings.Count(logs.String(), "cluster has no owner"))
}
