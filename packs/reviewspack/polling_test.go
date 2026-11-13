package reviewspack

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

type pollingMemory struct {
	gate, mu                     sync.Mutex
	row                          map[string]any
	reads, writes, scans         int
	readErr, writeErr, verifyErr error
	scanEntered, scanRelease     chan struct{}
}
type pollingMemoryLease struct{ m *pollingMemory }

func (l pollingMemoryLease) Context(ctx context.Context) context.Context { return ctx }
func (l pollingMemoryLease) Verify(context.Context) error                { return l.m.verifyErr }
func (l pollingMemoryLease) Release()                                    { l.m.gate.Unlock() }
func (m *pollingMemory) lock(context.Context, string) (requestLease, error) {
	m.gate.Lock()
	return pollingMemoryLease{m}, nil
}
func (m *pollingMemory) Rows(ctx context.Context, query string, _ map[string]string) ([]map[string]any, error) {
	m.mu.Lock()
	if query == "reviewSettingsAll" {
		m.scans++
		entered, release := m.scanEntered, m.scanRelease
		m.mu.Unlock()
		if entered != nil {
			close(entered)
			<-release
		}
		return nil, nil
	}
	defer m.mu.Unlock()
	m.reads++
	if query != "reviewInvitationPolling" || !memql.FreshReadFromContext(ctx) {
		return nil, errors.New("unexpected or cached polling read")
	}
	if m.readErr != nil {
		return nil, m.readErr
	}
	if m.row == nil {
		return nil, nil
	}
	row := map[string]any{}
	for key, value := range m.row {
		row[key] = value
	}
	return []map[string]any{row}, nil
}
func (m *pollingMemory) Write(ctx context.Context, mutation string, row map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mutation != "putReviewInvitationPolling" || !memql.HasRowVersionFence(ctx, pollingConcept, pollingRowID) {
		return errors.New("unfenced polling write")
	}
	if m.writeErr != nil {
		return m.writeErr
	}
	m.writes++
	m.row = map[string]any{"createdAt": dueNow.Add(time.Duration(m.writes) * time.Microsecond)}
	for key, value := range row {
		m.row[key] = value
	}
	return nil
}

func (m *pollingMemory) RowsWithList(context.Context, string, map[string]string, string, []string) ([]map[string]any, error) {
	return nil, errors.New("polling made an unexpected list read")
}
func (m *pollingMemory) provider(now *time.Time) *Provider {
	return &Provider{reader: m, writer: m, coordinatePolling: m.lock, now: func() time.Time { return *now }}
}
func pollingBody(t *testing.T, nodes []memorynodes.MemoryNode, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 {
		t.Fatalf("polling receipt count = %d", len(nodes))
	}
	var body map[string]any
	if err := json.Unmarshal(nodes[0].Payload, &body); err != nil {
		t.Fatal(err)
	}
	return body
}
func pollingStatusBody(t *testing.T, p *Provider) map[string]any {
	t.Helper()
	nodes, err := p.pollingStatus(operatorCtxFor("operator"), nil, 0)
	return pollingBody(t, nodes, err)
}
func pollingPoll(t *testing.T, p *Provider) {
	t.Helper()
	if _, err := p.pollDueRequests(fromAutomation(), nil, 0); err != nil {
		t.Fatal(err)
	}
}
func pollingStart(t *testing.T, p *Provider, interval, duration int) map[string]any {
	t.Helper()
	nodes, err := p.startPollingOverride(operatorCtxFor("operator"), map[string]any{"intervalMinutes": interval, "durationMinutes": duration}, 0)
	return pollingBody(t, nodes, err)
}

func TestPollingDefaultPersistsAcrossProvidersAndRestart(t *testing.T) {
	now, m := dueNow, &pollingMemory{}
	p := m.provider(&now)
	if body := pollingStatusBody(t, p); body["intervalMinutes"] != float64(15) || body["overrideActive"] != false {
		t.Fatalf("default status: %v", body)
	}
	pollingPoll(t, p)
	for minute := 1; minute < 15; minute++ {
		now = dueNow.Add(time.Duration(minute) * time.Minute)
		pollingPoll(t, m.provider(&now))
	}
	if m.scans != 1 || m.writes != 1 {
		t.Fatalf("normal scans=%d writes=%d", m.scans, m.writes)
	}
	now = dueNow.Add(15 * time.Minute)
	pollingPoll(t, m.provider(&now))
	if m.scans != 2 {
		t.Fatalf("scans at default boundary=%d", m.scans)
	}
}

func TestPollingMinuteSlotsDoNotSkipBecauseOfCallbackJitter(t *testing.T) {
	now, m := dueNow.Add(500*time.Millisecond), &pollingMemory{}
	p := m.provider(&now)
	pollingPoll(t, p)
	now = dueNow.Add(15*time.Minute + time.Millisecond)
	pollingPoll(t, p)
	if m.scans != 2 {
		t.Fatalf("normal jitter skipped a whole minute: %d", m.scans)
	}
	pollingStart(t, p, 1, 300)
	now = dueNow.Add(16*time.Minute + 500*time.Millisecond)
	pollingPoll(t, p)
	now = dueNow.Add(17*time.Minute + time.Millisecond)
	pollingPoll(t, p)
	if m.scans != 4 {
		t.Fatalf("fast jitter skipped a whole minute: %d", m.scans)
	}
}

func TestPollingOverrideExpiryCancelAndRestart(t *testing.T) {
	now, m := dueNow, &pollingMemory{}
	p := m.provider(&now)
	pollingPoll(t, p)
	body := pollingStart(t, p, 2, 5)
	if body["expiresAt"] != pollingTimestamp(dueNow.Add(5*time.Minute)) {
		t.Fatalf("deadline: %v", body)
	}
	now = dueNow.Add(2 * time.Minute)
	pollingPoll(t, m.provider(&now))
	now = dueNow.Add(4 * time.Minute)
	pollingPoll(t, m.provider(&now))
	if m.scans != 3 {
		t.Fatalf("fast scans=%d", m.scans)
	}
	if body = pollingStatusBody(t, p); body["nextEligibleAt"] != pollingTimestamp(dueNow.Add(19*time.Minute)) {
		t.Fatalf("next fast slot would be expired: %v", body)
	}
	now = dueNow.Add(5 * time.Minute)
	if body = pollingStatusBody(t, m.provider(&now)); body["intervalMinutes"] != float64(15) || body["overrideActive"] != false {
		t.Fatalf("expiry boundary: %v", body)
	}
	pollingPoll(t, p)
	now = dueNow.Add(19 * time.Minute)
	pollingPoll(t, p)
	if m.scans != 4 {
		t.Fatalf("scans after expiry=%d", m.scans)
	}
	pollingStart(t, p, 1, 300)
	now = now.Add(time.Minute)
	pollingPoll(t, p)
	nodes, err := p.cancelPollingOverride(operatorCtxFor("operator"), nil, 0)
	body = pollingBody(t, nodes, err)
	if body["intervalMinutes"] != float64(15) || body["overrideActive"] != false {
		t.Fatalf("cancel status: %v", body)
	}
	now = now.Add(time.Minute)
	pollingPoll(t, m.provider(&now))
	if m.scans != 5 {
		t.Fatalf("cancellation admitted another fast scan: %d", m.scans)
	}
	now = dueNow.Add(35 * time.Minute)
	pollingPoll(t, m.provider(&now))
	if m.scans != 6 {
		t.Fatalf("normal cadence after cancel: %d", m.scans)
	}
}

func TestPollingInputsAreWholeAndBoundedBeforeReading(t *testing.T) {
	for _, field := range []string{"intervalMinutes", "durationMinutes"} {
		bad := []any{nil, "1", 0, -1, 1.5, json.Number("1.5"), math.NaN(), math.Inf(1)}
		if field == "intervalMinutes" {
			bad = append(bad, 15)
		} else {
			bad = append(bad, 1441)
		}
		for _, value := range bad {
			now, m := dueNow, &pollingMemory{}
			args := map[string]any{"intervalMinutes": 1, "durationMinutes": 300}
			args[field] = value
			if _, err := m.provider(&now).startPollingOverride(operatorCtxFor("operator"), args, 0); err == nil {
				t.Errorf("accepted %s=%v", field, value)
			}
			if m.reads != 0 || m.writes != 0 {
				t.Errorf("invalid %s=%v reached storage", field, value)
			}
		}
	}
	for _, interval := range []int{1, 14} {
		for _, duration := range []int{1, 300, 1440} {
			now, m := dueNow, &pollingMemory{}
			body := pollingStart(t, m.provider(&now), interval, duration)
			if body["expiresAt"] != pollingTimestamp(now.Add(time.Duration(duration)*time.Minute)) {
				t.Fatalf("valid bounds: %v", body)
			}
		}
	}
}

func TestPollingPermissionRefusalPrecedesEveryReadAndWrite(t *testing.T) {
	for _, role := range []auth.Role{auth.RoleReader, auth.RoleWriter, "unknown", "org_admin"} {
		ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "moderator", Role: role})
		now, m := dueNow, &pollingMemory{}
		p := m.provider(&now)
		for _, call := range []func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error){p.pollingStatus, p.startPollingOverride, p.cancelPollingOverride, p.pollDueRequests} {
			if _, err := call(ctx, map[string]any{"intervalMinutes": 1, "durationMinutes": 300}, 0); err == nil {
				t.Errorf("%s admitted", role)
			}
		}
		if m.reads != 0 || m.writes != 0 || m.scans != 0 {
			t.Fatalf("%s refusal touched storage", role)
		}
	}
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleDeveloper, auth.RoleOwner} {
		now, m := dueNow, &pollingMemory{}
		ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "operator", Role: role})
		if _, err := m.provider(&now).startPollingOverride(ctx, map[string]any{"intervalMinutes": 1, "durationMinutes": 1}, 0); err != nil {
			t.Errorf("operator %s: %v", role, err)
		}
	}
}

func TestPollingInvalidSavedOverrideFallsBackTo15(t *testing.T) {
	valid := pollingState{interval: 1, started: dueNow, expires: dueNow.Add(time.Hour), lastStarted: dueNow}
	for _, mutate := range []func(*pollingState){
		func(s *pollingState) { s.interval = 0 }, func(s *pollingState) { s.interval = 15 }, func(s *pollingState) { s.started = time.Time{} },
		func(s *pollingState) { s.expires = time.Time{} }, func(s *pollingState) { s.expires = s.started },
		func(s *pollingState) { s.expires = s.started.Add(24*time.Hour + time.Nanosecond) }, func(s *pollingState) { s.started = dueNow.Add(time.Minute) },
	} {
		s := valid
		mutate(&s)
		if s.effectiveInterval(dueNow) != 15 {
			t.Fatalf("invalid override active: %+v", s)
		}
	}
}

func TestPollingConcurrentProvidersAdmitOnceAndCancelDuringScan(t *testing.T) {
	now, m := dueNow, &pollingMemory{}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.provider(&now).pollDueRequests(fromAutomation(), nil, 0)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if m.scans != 1 || m.writes != 1 {
		t.Fatalf("duplicate admission: scans=%d writes=%d", m.scans, m.writes)
	}
	p := m.provider(&now)
	pollingStart(t, p, 1, 300)
	now = now.Add(time.Minute)
	m.scanEntered, m.scanRelease = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := p.pollDueRequests(fromAutomation(), nil, 0); done <- err }()
	<-m.scanEntered
	cancelled := make(chan error, 1)
	go func() {
		_, err := m.provider(&now).cancelPollingOverride(operatorCtxFor("operator"), nil, 0)
		cancelled <- err
	}()
	select {
	case err := <-cancelled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(m.scanRelease)
		t.Fatal("cancellation waited for the ongoing scan")
	}
	close(m.scanRelease)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if body := pollingStatusBody(t, p); body["overrideActive"] != false {
		t.Fatalf("cancel while scan active: %v", body)
	}
}

func TestPollingStorageAndGateFailuresNeverScan(t *testing.T) {
	for _, failure := range []string{"read", "write", "verify", "gate", "missing-version", "bad-clock"} {
		now, m := dueNow, &pollingMemory{}
		p := m.provider(&now)
		errFail := errors.New("injected " + failure)
		switch failure {
		case "read":
			m.readErr = errFail
		case "write":
			m.writeErr = errFail
		case "verify":
			m.verifyErr = errFail
		case "gate":
			p.coordinatePolling = func(context.Context, string) (requestLease, error) { return nil, errFail }
		case "missing-version":
			m.row = map[string]any{}
		case "bad-clock":
			m.row = map[string]any{"createdAt": now, "lastStartedAt": "not a date"}
		}
		if _, err := p.pollDueRequests(fromAutomation(), nil, 0); err == nil {
			t.Errorf("%s did not fail", failure)
		}
		if m.scans != 0 || m.writes != 0 {
			t.Errorf("%s ran or persisted despite failure", failure)
		}
	}
}
