package calls

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestResourceChangeSubscriptionsAreScopedAndReleased(t *testing.T) {
	var updates resourceChanges
	a1, leaveA1 := updates.subscribe("a")
	a2, leaveA2 := updates.subscribe("a")
	b, leaveB := updates.subscribe("b")
	updates.notify("a")
	select {
	case <-a1:
	default:
		t.Fatal("first waiter did not wake")
	}
	select {
	case <-a2:
	default:
		t.Fatal("second waiter did not wake")
	}
	select {
	case <-b:
		t.Fatal("a different key woke")
	default:
	}
	next, leaveNext := updates.subscribe("a")
	leaveA1()
	leaveA2()
	updates.notify("a")
	select {
	case <-next:
	default:
		t.Fatal("older waiters removed a newer subscription")
	}
	leaveB()
	leaveNext()
	require.Empty(t, updates.waiting)

	first := resourceLibraryCursor(&resourceRow{ID: "one"})
	require.Len(t, first, 64)
	require.NotEqual(t, first, resourceLibraryCursor(&resourceRow{ID: "two"}))
	require.NotEqual(t, first, resourceLibraryCursor(&resourceRow{ID: "one", Version: time.Now()}))
	for _, invalid := range []string{"", strings.Repeat("z", 64)} {
		_, err := (&Service{}).WatchResources(context.Background(), callrules.Session{}, invalid)
		require.ErrorIs(t, err, callrules.ErrInvalid)
	}
}

func TestResourceWatchObservesCommittedRegisterAndReconcilesAcrossReplicas(t *testing.T) {
	cw, k, _ := commerceFixture(t, "resource-watch")
	if cw == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	session := callrules.Session{Site: cw.ref, Token: k.result.Session.Token}
	original, err := cw.svc.Resource(ctx, cw.ref, session.Token, callrules.ResourceRequest{Action: "list"})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		change, err := cw.svc.WatchResources(ctx, session, original.LibraryCursor)
		if err == nil && change.LibraryCursor == original.LibraryCursor {
			t.Errorf("unchanged cursor after register")
		}
		done <- err
	}()
	registerTestResource(t, cw, k, "resource-watch-0001")
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not wake the watch")
	}
	snapshot, err := cw.svc.Resource(ctx, cw.ref, session.Token, callrules.ResourceRequest{Action: "list"})
	require.NoError(t, err)
	replica := allowanceReplica(t, cw)
	changed, err := replica.WatchResources(ctx, session, original.LibraryCursor)
	require.NoError(t, err)
	require.Equal(t, snapshot.LibraryCursor, changed.LibraryCursor)
	_, err = replica.WatchResources(ctx, callrules.Session{Site: cw.ref}, snapshot.LibraryCursor)
	require.Error(t, err)
}
