package memql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// myAccounts AND accountSwitch, as the stream calls them (account switching,
// Task 1.4; account_switch_builtin.go). Real engines over a real Postgres, on
// the session account cast of session_account_db_test.go.

// signedIn is a person's own session with a sign-in session id, plus extra
// claims, on engine e.
func signedIn(t *testing.T, e *MemQLEngine, user string, role auth.Role, sid string, extra map[string]any) context.Context {
	t.Helper()
	ctx := ownSessionContext(t, context.Background(), user, role)
	claims := map[string]any{}
	if existing, ok := auth.ClaimsFromContext(ctx); ok {
		for k, v := range existing {
			claims[k] = v
		}
	}
	if sid != "" {
		claims["sid"] = sid
	}
	for k, v := range extra {
		claims[k] = v
	}
	return contextWithAccountScopeMemo(auth.ContextWithClaims(ctx, claims), e)
}

func callAccountBuiltin(e *MemQLEngine, ctx context.Context, call string) (map[string]any, error) {
	res, err := e.Execute(ctx, "builtin "+call)
	if err != nil {
		return nil, err
	}
	rows := MaterializeRows(res)
	if len(rows) != 1 {
		return nil, fmt.Errorf("%d rows", len(rows))
	}
	if payload, ok := rows[0]["payload"].(map[string]any); ok {
		return payload, nil
	}
	return rows[0], nil
}

// storedPayloads is the newest version of every row of a concept.
func storedPayloads(t *testing.T, e *MemQLEngine, concept string) []map[string]any {
	t.Helper()
	rows, err := authorityRows(context.Background(), e.database(), concept)
	require.NoError(t, err)
	out := []map[string]any{}
	for _, row := range rows {
		out = append(out, accountRowPayload(row))
	}
	return out
}

func activitiesOfSession(t *testing.T, e *MemQLEngine, sid string) []map[string]any {
	t.Helper()
	out := []map[string]any{}
	for _, p := range storedPayloads(t, e, "v1:identity:authActivity") {
		if BareShortId(stringFromAny(p["sessionId"])) == sid {
			out = append(out, p)
		}
	}
	return out
}

func refusedSwitchAudits(t *testing.T, e *MemQLEngine, user string) []map[string]any {
	t.Helper()
	out := []map[string]any{}
	for _, p := range storedPayloads(t, e, conceptIdentityAuditEvent) {
		if stringFromAny(p["action"]) == auditAccountSwitchRefused && BareShortId(stringFromAny(p["actorUserId"])) == user {
			out = append(out, p)
		}
	}
	return out
}

func TestMyAccountsListsTheCallersAccounts(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-list", nil)
	got, err := callAccountBuiltin(e, ctx, "myAccounts()")
	require.NoError(t, err)
	accounts, _ := got["accounts"].([]any)
	ids := []string{}
	for _, a := range accounts {
		ids = append(ids, stringFromAny(a.(map[string]any)["accountId"]))
	}
	want := accountIDsOf(personAccountsOf(t, e, "primary-owner"))
	require.Equal(t, want, ids)
	require.Contains(t, ids, "self")
	first := accounts[0].(map[string]any)
	require.Equal(t, true, first["primary"])
	require.Equal(t, "Primary", first["name"])
	require.Equal(t, "", got["sessionAccountId"], "nothing binds the account yet")
	require.Equal(t, "", got["sessionAccountSetBy"])

	// With the key bound on the context, both session fields are answered.
	bound := auth.ContextWithSessionAccount(ctx, "primary-owner", auth.SessionAccount{Account: "client", SetBy: auth.SessionAccountChosen})
	got, err = callAccountBuiltin(e, bound, "myAccounts()")
	require.NoError(t, err)
	require.Equal(t, "client", got["sessionAccountId"])
	require.Equal(t, auth.SessionAccountChosen, got["sessionAccountSetBy"])
}

func TestMyAccountsAndAccountSwitchNeedThePersonsOwnSession(t *testing.T) {
	e := sessionAccountCast(t)
	soon := time.Now().Add(time.Minute)
	badge := func() context.Context {
		ac := &auth.AccessContext{UserId: "primary-owner", Role: auth.RoleReader}
		a, err := auth.ForwardedAuthorityForUser(ac, auth.ForwardedClassBadge, auth.RoleReader, soon, time.Now())
		require.NoError(t, err)
		verified, err := auth.VerifyForwardedAuthority(a, time.Now())
		require.NoError(t, err)
		claims := map[string]string{"sid": "sid-x"}
		for k, v := range a.Principal().Claims {
			claims[k] = v
		}
		return contextWithAccountScopeMemo(auth.BindForwardedContext(context.Background(), claims, verified, a), e)
	}()
	operator := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), map[string]any{"sub": auth.OperatorSubject, "role": "owner", "sid": "sid-x"}),
		&auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner})
	cases := map[string]context.Context{
		"app session":     signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-x", map[string]any{"class": auth.ForwardedClassAppSession}),
		"service account": signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-x", map[string]any{"class": auth.ForwardedClassServiceAccount}),
		"badge":           badge,
		"forwarded on behalf": contextWithAccountScopeMemo(auth.ContextWithClaims(auth.ContextWithUserActor(context.Background(), "primary-owner"),
			map[string]any{"sub": "primary-owner", "sid": "sid-x"}), e),
		"operator credential": operator,
		"no sign-in session":  signedIn(t, e, "primary-owner", auth.RoleOwner, "", nil),
	}
	for name, ctx := range cases {
		for _, call := range []string{"myAccounts()", `accountSwitch(accountId: "client")`} {
			_, err := callAccountBuiltin(e, ctx, call)
			require.Error(t, err, "%s: %s", name, call)
			require.Contains(t, err.Error(), auth.PersonSessionRequired, "%s: %s", name, call)
		}
	}
	require.Empty(t, storedSessionAccountRows(t, e, "sid-x"))
}

func TestAccountSwitchWritesTheSessionAndOneActivityRow(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-sw", nil)
	got, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "client")`)
	require.NoError(t, err)
	require.Equal(t, "client", got["accountId"])
	require.Equal(t, auth.SessionAccountChosen, got["setBy"])

	row := storedSessionAccount(t, e, "sid-sw")
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountChosen, row.SetBy)
	require.Equal(t, "client", lastAccountOf(t, e, "primary-owner"))

	acts := activitiesOfSession(t, e, "sid-sw")
	require.Len(t, acts, 1)
	require.Equal(t, "success", acts[0]["outcome"])
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(acts[0]["actorUserId"])))
	detail, _ := acts[0]["detail"].(map[string]any)
	require.Equal(t, "client", detail["toAccountId"])
}

func TestTheFirstChoiceIsRecordedAsChosen(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-first", nil)
	// The session has its default row first, as a stream's first request writes it.
	startSession(t, e, "sid-first", "primary-owner", "")
	_, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "client")`)
	require.NoError(t, err)
	_, err = callAccountBuiltin(e, ctx, `accountSwitch(accountId: "other")`)
	require.NoError(t, err)

	byTo := map[string]map[string]any{}
	for _, a := range activitiesOfSession(t, e, "sid-first") {
		detail, _ := a["detail"].(map[string]any)
		byTo[stringFromAny(detail["toAccountId"])] = a
	}
	require.Len(t, byTo, 2)
	require.Equal(t, activityAccountChosen, byTo["client"]["action"])
	require.Equal(t, activityAccountSwitched, byTo["other"]["action"])
	detail, _ := byTo["other"]["detail"].(map[string]any)
	require.Equal(t, "client", detail["fromAccountId"])
	detail, _ = byTo["client"]["detail"].(map[string]any)
	require.Equal(t, "self", detail["fromAccountId"])
}

func TestAnAccountSwitchToAnAccountThePersonIsNotInIsRefusedAndAudited(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := signedIn(t, e, "developer-a", auth.RoleDeveloper, "sid-no", nil)
	_, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "other")`)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "account_switch_refused:"), err.Error())

	require.Empty(t, storedSessionAccountRows(t, e, "sid-no"))
	require.Empty(t, activitiesOfSession(t, e, "sid-no"))
	audits := refusedSwitchAudits(t, e, "developer-a")
	require.Len(t, audits, 1)
	require.Equal(t, "account", audits[0]["targetType"])
	detail, _ := audits[0]["detail"].(map[string]any)
	require.Equal(t, "other", detail["accountId"])
}

func TestAScopedRolesPersonAndAClientViewerMayCallBoth(t *testing.T) {
	e := sessionAccountCast(t)
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	seedMembership(t, e, "acct-client", "scoped", "active")
	installScopedRole(t, "client-lead", "client")

	for name, ctx := range map[string]context.Context{
		"a role scoped to one account": signedIn(t, e, "scoped", auth.Role("client-lead"), "sid-scoped", nil),
		"a client account's viewer":    signedIn(t, e, "developer-a", auth.RoleDeveloper, "sid-viewer", nil),
	} {
		got, err := callAccountBuiltin(e, ctx, "myAccounts()")
		require.NoError(t, err, name)
		accounts, _ := got["accounts"].([]any)
		require.NotEmpty(t, accounts, name)
		_, err = callAccountBuiltin(e, ctx, `accountSwitch(accountId: "client")`)
		require.NoError(t, err, name)
	}
	require.Equal(t, "client", storedSessionAccount(t, e, "sid-scoped").AccountID)
	require.Equal(t, "client", storedSessionAccount(t, e, "sid-viewer").AccountID)
}

func TestARoleScopedToThePrimaryAccountPlacesItsHolderThere(t *testing.T) {
	e := sessionAccountCast(t)
	seedPrincipal(t, e, "primary-scoped", auth.Role("self-lead"))
	installScopedRole(t, "self-lead", "self")
	require.Equal(t, []PersonAccount{{AccountID: "self", Name: "Primary", Primary: true, Role: "self-lead"}}, personAccountsOf(t, e, "primary-scoped"))
}

func TestAccountSwitchReportsAnActivityFailureWithoutUndoingTheSwitch(t *testing.T) {
	e := sessionAccountCast(t)
	e.accountRecordExecutor = func(context.Context, string) (*ExecuteResult, error) {
		return nil, errors.New("activity write unavailable")
	}
	ctx := signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-audit-failure", nil)
	_, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "client")`)
	require.ErrorContains(t, err, "account switch activity")
	// The record failed AFTER the commit. The caller hears about it, and the
	// implementation does not pretend the switch was rolled back.
	require.Equal(t, "client", storedSessionAccount(t, e, "sid-audit-failure").AccountID)
	require.Equal(t, "client", lastAccountOf(t, e, "primary-owner"))
	require.Empty(t, activitiesOfSession(t, e, "sid-audit-failure"))
}

func TestARefusedSwitchReportsAnAuditFailure(t *testing.T) {
	e := sessionAccountCast(t)
	e.accountRecordExecutor = func(context.Context, string) (*ExecuteResult, error) {
		return nil, errors.New("audit write unavailable")
	}
	ctx := signedIn(t, e, "developer-a", auth.RoleDeveloper, "sid-refusal-audit-failure", nil)
	_, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "other")`)
	require.ErrorIs(t, err, ErrAccountSwitchRefused)
	require.ErrorContains(t, err, "account switch refusal audit")
	require.Empty(t, storedSessionAccountRows(t, e, "sid-refusal-audit-failure"))
	require.Empty(t, refusedSwitchAudits(t, e, "developer-a"))
}
