package server

// Route tests for the private room bodies of step 1 (design record memql-callkey
// docs/design/2026-12-01-private-rooms.md, "Routes and contracts"). No route was added:
// the workflows route takes a fifth typed request, start and join take a privateRoomId,
// a quote names its room, and the session reply names the room a seat is in. These hold
// the handler to what is its own: which body it accepts, the cap each body is read
// under, the session it requires, what it hands the service, which status each refusal
// gets, and that NO ANSWER FOR A PRIVATE CALL CARRIES A LINK'S TOKEN.
//
// Who may act, and every closure of a private call, is the service's and is tested
// against a database in integrations/calls (private_rooms_db_test.go and
// private_never_db_test.go, one test per row of the record's never table).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// privateTestRoom is a saved room's id in the shape the service gives one.
const privateTestRoom = "0123456789abcdef0123456789abcdef"

// privateRoomHandlerFake is the rig's calls service with saved private rooms beside it:
// the workflows route's typed services, the account route, and a seat's session that
// names its room. It records what the handler handed over and answers what a test set.
type privateRoomHandlerFake struct {
	*workflowHandlerFake
	site    calls.SiteRef
	token   string
	request *calls.PrivateRoomRequest
	result  calls.PrivateRoomResult
	err     error
	asked   int
	// room is what SessionCall answers as the private room the session's seat is in.
	room *calls.PrivateRoomCall
	// account is the last account request, and quote what a quote_call answers.
	account *calls.AccountRequest
	quote   *calls.CallQuote
	// start is what Start answers in place of the rig's default, when a test set one.
	start *calls.StartResult
}

func (f *privateRoomHandlerFake) Start(ctx context.Context, sess calls.Session, body calls.StartBody) (calls.StartResult, error) {
	result, err := f.workflowHandlerFake.Start(ctx, sess, body)
	if err == nil && f.start != nil {
		return *f.start, nil
	}
	return result, err
}

func (f *privateRoomHandlerFake) PrivateRoom(_ context.Context, site calls.SiteRef, token string, req calls.PrivateRoomRequest) (calls.PrivateRoomResult, error) {
	f.asked++
	f.site, f.token = site, token
	f.request = &req
	return f.result, f.err
}

func (f *privateRoomHandlerFake) SessionCall(ctx context.Context, sess calls.Session) (calls.SeatCall, error) {
	call, err := f.workflowHandlerFake.SessionCall(ctx, sess)
	if err == nil {
		call.PrivateRoom = f.room
	}
	return call, err
}

func (f *privateRoomHandlerFake) Account(_ context.Context, _ calls.SiteRef, _ string, r *calls.AccountRequest) (calls.AccountResult, error) {
	f.account = r
	return calls.AccountResult{Quote: f.quote, Authenticated: true, Credentials: []calls.AccountCredential{}}, nil
}

func privateRoomRig(t *testing.T) (*callsRig, *privateRoomHandlerFake) {
	t.Helper()
	rig := newCallsRig(t)
	svc := &privateRoomHandlerFake{
		workflowHandlerFake: &workflowHandlerFake{callsFakeService: rig.svc},
		result:              calls.PrivateRoomResult{Rooms: []calls.PrivateRoomInfo{}, Limits: calls.CurrentPrivateRoomLimits()},
	}
	rig.h = NewCallsHandler(svc, nil, rig.clock.now)
	return rig, svc
}

var privateTestConfirm = map[string]any{"adult": true, "noMinors": true, "terms": "2026-11"}

func privateStartBody(t *testing.T) string {
	t.Helper()
	return callsJSON(t, map[string]any{
		"privateRoomId": privateTestRoom, "quoteId": "quote-1", "idempotencyKey": "operation-00000001",
		"name": "Ada", "confirm": privateTestConfirm,
	})
}

func privateJoinBody(t *testing.T) string {
	t.Helper()
	return callsJSON(t, map[string]any{"privateRoomId": privateTestRoom, "name": "Ada", "confirm": privateTestConfirm})
}

func privateTestCamera() calls.ResourceInfo {
	return calls.ResourceInfo{
		ResourceSpec: calls.ResourceSpec{Label: "Door", Kind: "camera", Video: true, MaxWidth: 1280, MaxHeight: 720, MaxFPS: 30, MaxBitrateKbps: 2500},
		ID:           "cam1", Revision: 2, Status: "ready",
	}
}

const privateTestCameraJSON = `{"label":"Door","kind":"camera","audio":false,"video":true,"maxWidth":1280,"maxHeight":720,"maxFPS":30,"maxBitrateKbps":2500,"id":"cam1","revision":2,"status":"ready","humanHold":false}`

// ---------------------------------------------------------------------------
// the workflows route's fifth typed request
// ---------------------------------------------------------------------------

// A PRIVATE ROOM REQUEST IS ONE OF FIVE, and a body holds exactly one. It needs the
// session cookie before anything is decoded, the strict decoder refuses a field nobody
// reads (the room code and the agent grant are later steps', so a body that names one is
// a client ahead of the engine, refused rather than half obeyed), and nothing refused
// here reaches the service.
func TestAPrivateRoomRequestIsOneTypedRequestOfTheWorkflowsRoute(t *testing.T) {
	save := `"action":"save","requestId":"request-00000001","room":{"name":"Shop floor"}`
	for name, tc := range map[string]struct {
		body   string
		cookie bool
		status int
		reply  string
		asked  int
	}{
		"a list with no session":         {`{"privateRoom":{"action":"list"}}`, false, http.StatusUnauthorized, `{"error":"no_session"}`, 0},
		"a save with no session":         {`{"privateRoom":{` + save + `}}`, false, http.StatusUnauthorized, `{"error":"no_session"}`, 0},
		"a list":                         {`{"privateRoom":{"action":"list"}}`, true, http.StatusOK, "", 1},
		"a save":                         {`{"privateRoom":{` + save + `}}`, true, http.StatusOK, "", 1},
		"a remove":                       {`{"privateRoom":{"action":"remove","id":"` + privateTestRoom + `","expectedRevision":2}}`, true, http.StatusOK, "", 1},
		"an action the service refuses":  {`{"privateRoom":{"action":"open"}}`, true, http.StatusOK, "", 1},
		"beside a resource request":      {`{"privateRoom":{"action":"list"},"resource":{"action":"list"}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"beside a workflow request":      {`{"privateRoom":{"action":"list"},"workflow":{"action":"catalog"}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"beside a resource watch":        {`{"privateRoom":{"action":"list"},"resourceWatch":{"cursor":"a"}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"null":                           {`{"privateRoom":null}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"a list of requests":             {`{"privateRoom":[{"action":"list"}]}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"a room code, which is step 2's": {`{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"Shop floor","code":"4821"}}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"an access the type has no room for": {`{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"Shop floor","agents":["grant1"]}}}`,
			true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"a key the request does not own":  {`{"privateRoom":{"action":"list","keyId":"other"}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"cameras that are not a list":     {`{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"Shop floor","cameras":"cam1"}}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
		"a visit length that is a string": {`{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"Shop floor","visitMinutes":"60"}}}`, true, http.StatusBadRequest, `{"error":"invalid"}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			rig, svc := privateRoomRig(t)
			cookie := ""
			if tc.cookie {
				cookie = rig.secrets.hostSession
			}
			rec := rig.post("/calls/workflows", tc.body, cookie)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.reply != "" {
				assertCallsReply(t, rec, tc.status, tc.reply)
			}
			require.Equal(t, tc.asked, svc.asked, "how often the service was asked")
			require.Zero(t, svc.invoked, "another typed request's service was asked")
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assertNoCallsCookie(t, rec)
		})
	}
}

// WHAT THE REQUEST SAYS REACHES THE SERVICE AS SENT, with the row's site and the token
// the cookie carried: the handler decides nothing about a room.
func TestAPrivateRoomRequestReachesTheServiceAsSent(t *testing.T) {
	site := calls.SiteRef{SiteID: callsTestSite, OwnerUserID: callsTestOwner, Deployable: callsTestDeployable}

	t.Run("a new room", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":" Shop floor ","cameras":["cam2","cam1"],"visitMinutes":45,"access":"owner","insights":true}}}`, rig.secrets.hostSession)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		// As typed, the name's spaces included: making a spec normal is the service's.
		want := calls.PrivateRoomRequest{Action: "save", RequestID: "request-00000001",
			Room: &calls.PrivateRoomSpec{Name: " Shop floor ", Cameras: []string{"cam2", "cam1"}, VisitMinutes: 45, Access: "owner", Insights: true}}
		require.Equal(t, want, *svc.request)
		require.Equal(t, site, svc.site)
		require.Equal(t, rig.secrets.hostSession, svc.token)
	})

	t.Run("an edit names the room and the revision it read", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"save","id":"`+privateTestRoom+`","expectedRevision":3,"room":{"name":"Shop floor","cameras":[]}}}`, rig.secrets.hostSession)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		want := calls.PrivateRoomRequest{Action: "save", ID: privateTestRoom, ExpectedRevision: 3, Room: &calls.PrivateRoomSpec{Name: "Shop floor", Cameras: []string{}}}
		require.Equal(t, want, *svc.request)
	})

	t.Run("a remove", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"remove","id":"`+privateTestRoom+`","expectedRevision":4}}`, rig.secrets.hostSession)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, calls.PrivateRoomRequest{Action: "remove", ID: privateTestRoom, ExpectedRevision: 4}, *svc.request)
	})

	// The site is the row's, whatever spelling the stamp used, as on every calls route.
	t.Run("the site is the row's", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		rig.stamp[CallsStampSiteHeader] = "v1:platform:site:" + callsTestSite
		rig.stamp[CallsStampOwnerHeader] = "v1:identity:user:" + callsTestOwner
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, site, svc.site)
	})

	// A stamp that does not check out is the one 404 and reaches nothing, as on every route.
	t.Run("a forged owner reaches nothing", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		rig.stamp[CallsStampOwnerHeader] = callsTestStranger
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusNotFound, callsNotFound)
		require.Zero(t, svc.asked)
	})
}

// THE REPLY IS THE ROOMS AND THE LIMITS, in lowerCamel, and nothing else: no key, no
// code, no link.
func TestThePrivateRoomReplySpeaksLowerCamel(t *testing.T) {
	t.Run("no room yet", func(t *testing.T) {
		rig, _ := privateRoomRig(t)
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusOK,
			`{"rooms":[],"limits":{"maxRooms":8,"maxCameras":8,"ownerSeats":2,"defaultVisitMinutes":60,"verificationSeconds":300}}`)
	})

	t.Run("a room with a camera and an open visit", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		svc.result.Rooms = []calls.PrivateRoomInfo{
			{ID: privateTestRoom, Name: "Shop floor", Cameras: []calls.ResourceInfo{privateTestCamera()}, VisitMinutes: 60,
				Access: "owner", Revision: 3, Open: true, CallID: callsTestRoomID, UpdatedAt: callsT0},
			{ID: strings.Repeat("f", 32), Name: "Desk", Cameras: []calls.ResourceInfo{}, VisitMinutes: 10, Access: "owner", Insights: true, Revision: 1, UpdatedAt: callsT0},
		}
		rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusOK, `{"rooms":[`+
			`{"id":"`+privateTestRoom+`","name":"Shop floor","cameras":[`+privateTestCameraJSON+`],"visitMinutes":60,"access":"owner","insights":false,"revision":3,"open":true,"callId":"room1","updatedAt":"2026-11-18T12:00:00Z"},`+
			`{"id":"ffffffffffffffffffffffffffffffff","name":"Desk","cameras":[],"visitMinutes":10,"access":"owner","insights":true,"revision":1,"open":false,"updatedAt":"2026-11-18T12:00:00Z"}`+
			`],"limits":{"maxRooms":8,"maxCameras":8,"ownerSeats":2,"defaultVisitMinutes":60,"verificationSeconds":300}}`)
	})
}

// AN EMBEDDER WITHOUT SAVED ROOMS ANSWERS THE ONE 404, as one without the resource
// watch does, and the other typed requests of the route are still served.
func TestAnEmbedderWithoutPrivateRoomsAnswersTheOne404(t *testing.T) {
	rig := newCallsRig(t)
	svc := &workflowHandlerFake{callsFakeService: rig.svc}
	rig.h = NewCallsHandler(svc, nil, rig.clock.now)
	rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
	assertCallsReply(t, rec, http.StatusNotFound, callsNotFound)
	require.Zero(t, svc.invoked)
	rec = rig.post("/calls/workflows", `{"resource":{"action":"list"}}`, rig.secrets.hostSession)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, svc.invoked)
}

// ---------------------------------------------------------------------------
// the caps
// ---------------------------------------------------------------------------

// EACH CHANGED BODY IS READ UNDER ITS ROUTE'S EXISTING CAP: a private room request under
// the workflows route's 128 KiB, a private start under the start's 4 KiB, a join by room
// under the 1 KiB every join has, and a private quote under the account route's 64 KiB.
// A body over its cap is refused before the site is read and before the service is asked.
func TestPrivateRoomBodiesAreHeldToTheirRoutesCaps(t *testing.T) {
	pad := func(n int) string { return strings.Repeat("a", n) }
	for name, tc := range map[string]struct {
		path string
		body func(n int) string
		cap  int64
	}{
		"a private room request": {"/calls/workflows", func(n int) string {
			return `{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"` + pad(n) + `"}}}`
		}, memql.CallsWorkflowBodyBytes},
		"a private start": {"/calls/start", func(n int) string {
			return `{"privateRoomId":"` + privateTestRoom + `","idempotencyKey":"operation-00000001","name":"Ada","quoteId":"` + pad(n) + `"}`
		}, memql.CallsScheduleBodyBytes},
		"a join by room": {"/calls/join", func(n int) string {
			return `{"privateRoomId":"` + privateTestRoom + `","name":"` + pad(n) + `"}`
		}, memql.CallsSmallBodyBytes},
		"a private quote": {"/calls/account", func(n int) string {
			return `{"action":"quote_call","privateRoomId":"` + privateTestRoom + `","accountId":"` + pad(n) + `"}`
		}, memql.CallsAccountBodyBytes},
	} {
		t.Run(name+" over its cap", func(t *testing.T) {
			rig, svc := privateRoomRig(t)
			rec := rig.post(tc.path, tc.body(int(tc.cap)), rig.secrets.hostSession)
			assertCallsReply(t, rec, http.StatusRequestEntityTooLarge, `{"error":"too_large"}`)
			require.Empty(t, rig.svc.got, "a body over its cap reached the service: %v", rig.svc.ops())
			require.Zero(t, svc.asked)
			require.Nil(t, svc.account)
			assertNoCallsCookie(t, rec)
		})
		// A body just under the cap is read and handed on: the cap is the route's, and what
		// a field may hold is the service's to say.
		t.Run(name+" under its cap", func(t *testing.T) {
			rig, svc := privateRoomRig(t)
			rig.svc.refusals["Join"] = callsFakeRefusal{result: rig.svc.admission(true)}
			body := tc.body(0)
			body = tc.body(int(tc.cap) - len(body) - 1)
			require.Less(t, int64(len(body)), tc.cap)
			rec := rig.post(tc.path, body, rig.secrets.hostSession)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			switch tc.path {
			case "/calls/workflows":
				require.Equal(t, 1, svc.asked)
			case "/calls/account":
				require.NotNil(t, svc.account)
			default:
				require.NotEmpty(t, rig.svc.got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// start
// ---------------------------------------------------------------------------

// A PRIVATE START NAMES ITS ROOM AND ANSWERS NO TOKEN. The service the rig fakes answers
// a call's two link tokens on every start, as an ordinary start does; the handler's
// private reply has no field for either, so a service that answered one by mistake
// could not put a link's secret on the wire.
func TestAPrivateStartReachesTheServiceAndAnswersNoLinkToken(t *testing.T) {
	rig := newCallsRig(t)
	rec := rig.post("/calls/start", privateStartBody(t), rig.secrets.hostSession)
	assertCallsReply(t, rec, http.StatusOK, `{"call":{"id":"room1"},"join":{"outcome":"admit","url":"wss://media.example.test","pass":"`+
		rig.secrets.pass+`","identity":"identity1","host":true,"expiresInMs":120000}}`)
	assertNoCallsCookie(t, rec)
	want := calls.StartBody{
		QuoteID: "quote-1", IdempotencyKey: "operation-00000001", Name: "Ada",
		Confirm: calls.Confirmation{Adult: true, NoMinors: true, Terms: "2026-11"}, PrivateRoomID: privateTestRoom,
	}
	got := rig.svc.last()
	require.Equal(t, want, got.start)
	require.Equal(t, rig.secrets.hostSession, got.session.Token)

	// An ordinary start still answers its links: the private reply is chosen by the
	// request naming a room, and by nothing the service says.
	rec = rig.post("/calls/start", callsStartBody, rig.secrets.hostSession)
	require.Contains(t, rec.Body.String(), `"guestToken":"`+rig.secrets.guestLink+`"`)
	require.Equal(t, "", rig.svc.last().start.PrivateRoomID)

	t.Run("no session", func(t *testing.T) {
		rig := newCallsRig(t)
		rec := rig.post("/calls/start", privateStartBody(t), "")
		assertCallsReply(t, rec, http.StatusUnauthorized, `{"error":"no_session"}`)
		require.Empty(t, rig.svc.got)
	})

	// A title is the saved room's name, never a request's: the service refuses one, and the
	// handler hands it on as sent so that it can.
	t.Run("a title is the service's to refuse", func(t *testing.T) {
		rig := newCallsRig(t)
		rig.svc.refusals["Start"] = callsFakeRefusal{err: calls.ErrInvalid}
		rec := rig.post("/calls/start", callsJSON(t, map[string]any{"privateRoomId": privateTestRoom, "quoteId": "quote-1",
			"idempotencyKey": "operation-00000001", "name": "Ada", "title": "Not the room's name", "confirm": privateTestConfirm}), rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusBadRequest, `{"error":"invalid"}`)
		require.Equal(t, "Not the room's name", rig.svc.last().start.Title)
	})

	// A start whose seat waits for room on the media server answers the call and the wait,
	// and still no token, although the service named both.
	t.Run("a start that waits", func(t *testing.T) {
		rig, svc := privateRoomRig(t)
		svc.start = &calls.StartResult{
			Call: calls.CallLinks{ID: callsTestRoomID, GuestToken: rig.secrets.guestLink, HostToken: rig.secrets.hostLink},
			Join: calls.JoinResult{Outcome: calls.OutcomeQueue, Reason: "capacity", Position: 1, RetryAfter: 3 * time.Second},
		}
		rec := rig.post("/calls/start", privateStartBody(t), rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusOK, `{"call":{"id":"room1"},"join":{"outcome":"queue","reason":"capacity","host":false,"retryAfterMs":3000,"position":1}}`)
		require.Equal(t, "3", rec.Header().Get("Retry-After"))
	})
}

// ---------------------------------------------------------------------------
// join
// ---------------------------------------------------------------------------

// A JOIN BY ROOM TAKES THE SESSION COOKIE AND NOTHING ELSE. The room's id is a lookup,
// never a credential: without a cookie that could be a session the request is answered
// no session before the site is read, so a stranger holding an id costs no read and
// learns nothing about it.
func TestAJoinByPrivateRoomTakesTheSessionCookie(t *testing.T) {
	t.Run("no cookie", func(t *testing.T) {
		rig := newCallsRig(t)
		rec := rig.post("/calls/join", privateJoinBody(t), "")
		assertCallsReply(t, rec, http.StatusUnauthorized, `{"error":"no_session"}`)
		assertNoCallsCookie(t, rec)
		require.Empty(t, rig.svc.got, "a join by room with no session reached the service: %v", rig.svc.ops())
	})

	t.Run("a cookie that could not be a session", func(t *testing.T) {
		rig := newCallsRig(t)
		rec := rig.post("/calls/join", privateJoinBody(t), "not-a-session")
		assertCallsReply(t, rec, http.StatusUnauthorized, `{"error":"no_session"}`)
		assertCallsCookieCleared(t, rec)
		require.Empty(t, rig.svc.got)
	})

	// A link beside the room does not stand in for the cookie: the request still needs the
	// session, and with one both go through as sent for the service to refuse.
	t.Run("a link beside the room is no credential", func(t *testing.T) {
		rig := newCallsRig(t)
		body := callsJSON(t, map[string]any{"privateRoomId": privateTestRoom, "token": rig.secrets.guestLink, "name": "Ada", "confirm": privateTestConfirm})
		rec := rig.post("/calls/join", body, "")
		assertCallsReply(t, rec, http.StatusUnauthorized, `{"error":"no_session"}`)
		require.Empty(t, rig.svc.got)

		rig.svc.refusals["Join"] = callsFakeRefusal{err: calls.ErrInvalid}
		rec = rig.post("/calls/join", body, rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusBadRequest, `{"error":"invalid"}`)
		got := rig.svc.last().join
		require.Equal(t, privateTestRoom, got.PrivateRoomID)
		require.Equal(t, rig.secrets.guestLink, got.Token)
	})

	t.Run("the owner's session", func(t *testing.T) {
		rig := newCallsRig(t)
		rig.svc.refusals["Join"] = callsFakeRefusal{result: rig.svc.admission(true)}
		rec := rig.post("/calls/join", privateJoinBody(t), rig.secrets.hostSession)
		assertCallsReply(t, rec, http.StatusOK, `{"outcome":"admit","url":"wss://media.example.test","pass":"`+rig.secrets.pass+
			`","identity":"identity1","host":true,"expiresInMs":120000}`)
		// The session is the one they brought, so the browser is handed nothing new.
		assertNoCallsCookie(t, rec)
		got := rig.svc.last()
		require.Equal(t, calls.JoinBody{Name: "Ada", Confirm: calls.Confirmation{Adult: true, NoMinors: true, Terms: "2026-11"}, PrivateRoomID: privateTestRoom}, got.join)
		require.NotNil(t, got.session)
		require.Equal(t, rig.secrets.hostSession, got.session.Token)
		require.Equal(t, calls.SiteRef{SiteID: callsTestSite, OwnerUserID: callsTestOwner, Deployable: callsTestDeployable}, got.site)
	})

	// A join that names nothing is still refused as it always was: the new field did not
	// loosen the route.
	t.Run("a join that names nothing", func(t *testing.T) {
		rig := newCallsRig(t)
		rec := rig.post("/calls/join", callsJSON(t, map[string]any{"name": "Ada", "confirm": privateTestConfirm}), "")
		assertCallsReply(t, rec, http.StatusBadRequest, `{"error":"invalid"}`)
		require.Empty(t, rig.svc.got)
	})
}

// ---------------------------------------------------------------------------
// the quote and the session
// ---------------------------------------------------------------------------

// A PRIVATE QUOTE NAMES ITS ROOM, on the way in and on the way out, on the account
// route every quote uses.
func TestAPrivateQuoteNamesItsRoom(t *testing.T) {
	rig, svc := privateRoomRig(t)
	svc.quote = &calls.CallQuote{
		CallConfiguration: calls.PrivateVisitConfiguration(1, 60, false), PrivateRoomID: privateTestRoom,
		QuoteID: "quote-1", RateMicroDollarsPerMinute: 7500, MaxCostCents: 45, ExpiresAt: callsT0.Add(5 * time.Minute), ExpiresInMs: 300000,
	}
	rec := rig.post("/calls/account", `{"action":"quote_call","accountId":"account-1","privateRoomId":"`+privateTestRoom+`"}`, rig.secrets.hostSession)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, calls.AccountRequest{Action: "quote_call", AccountID: "account-1", PrivateRoomID: privateTestRoom}, *svc.account)

	var reply struct {
		Quote map[string]json.RawMessage `json:"quote"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	require.JSONEq(t, `"`+privateTestRoom+`"`, string(reply.Quote["privateRoomId"]))
	require.JSONEq(t, `"quote-1"`, string(reply.Quote["quoteId"]))
	// Two owner devices, the approved agent and the live camera each hold a place.
	require.JSONEq(t, `4`, string(reply.Quote["participantLimit"]))
	require.JSONEq(t, `true`, string(reply.Quote["resources"]))
	// Never transcription: the configuration is the engine's, and the wire leaves an
	// absent mode out.
	require.NotContains(t, reply.Quote, "transcription")
	require.NotContains(t, reply.Quote, "participationMode")

	// An ordinary quote says nothing of a room: the field is absent, not empty.
	svc.quote = &calls.CallQuote{CallConfiguration: calls.CallConfiguration{ParticipantLimit: 2, DurationMinutes: 30, RateVersion: calls.PreviewRateVersion}, QuoteID: "quote-2"}
	rec = rig.post("/calls/account", `{"action":"quote_call","accountId":"account-1","participantLimit":2,"durationMinutes":30}`, rig.secrets.hostSession)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "privateRoomId")
	require.Equal(t, "", svc.account.PrivateRoomID)
}

// A SEAT IN A PRIVATE CALL IS TOLD ITS ROOM: its id and name, who may enter, its cameras
// as the library lists them, and which one is live. A seat in any other call is told
// nothing of one (TestCallsRepliesSpeakLowerCamel holds an ordinary session's reply to
// its exact bytes, which carry no privateRoom).
func TestASeatsSessionNamesItsPrivateRoom(t *testing.T) {
	rig, svc := privateRoomRig(t)
	svc.room = &calls.PrivateRoomCall{ID: privateTestRoom, Name: "Shop floor", Access: "owner",
		Cameras: []calls.ResourceInfo{privateTestCamera()}, LiveCameraID: "cam1", LiveCameraLabel: "Door"}
	rec := rig.get("/calls/session", rig.secrets.hostSession)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var reply map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	require.JSONEq(t, `{"id":"`+privateTestRoom+`","name":"Shop floor","access":"owner","cameras":[`+privateTestCameraJSON+`],"liveCameraId":"cam1","liveCameraLabel":"Door"}`,
		string(reply["privateRoom"]))

	// A room with no camera, or none live: the absent parts are absent.
	svc.room = &calls.PrivateRoomCall{ID: privateTestRoom, Name: "Desk", Access: "owner"}
	rec = rig.get("/calls/session", rig.secrets.hostSession)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	require.JSONEq(t, `{"id":"`+privateTestRoom+`","name":"Desk","access":"owner"}`, string(reply["privateRoom"]))

	svc.room = nil
	rec = rig.get("/calls/session", rig.secrets.hostSession)
	require.NotContains(t, rec.Body.String(), "privateRoom")
}

// ---------------------------------------------------------------------------
// the refusals
// ---------------------------------------------------------------------------

// EVERY PRIVATE ROOM REFUSAL HAS ONE STATUS AND ITS STABLE REASON, and a stranger's has
// neither a reason nor anything else: the one 404 a link that opens nothing gets.
func TestPrivateRoomRefusalsMapToTheirStatus(t *testing.T) {
	refuse := func(class error, reason string) error {
		return calls.Refuse(class, reason, "detail the wire never carries")
	}
	type answer struct {
		err    error
		result calls.JoinResult
		status int
		body   string
	}
	stranger := answer{err: fmtWrap(calls.ErrNotFound, "nothing here opens for this request"), status: http.StatusNotFound, body: callsNotFound}

	t.Run("the private room request", func(t *testing.T) {
		for name, tc := range map[string]answer{
			"another Callkey's room, or none":        stranger,
			"private rooms are off":                  {err: refuse(calls.ErrForbidden, calls.ReasonPrivateRoomsDisabled), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"private_rooms_disabled"}`},
			"not a person's own account session":     {err: refuse(calls.ErrForbidden, "passkey_required"), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"passkey_required"}`},
			"a ninth room":                           {err: refuse(calls.ErrConflict, calls.ReasonPrivateRoomLimit), status: http.StatusConflict, body: `{"error":"conflict","reason":"private_room_limit"}`},
			"a camera that is not in the library":    {err: refuse(calls.ErrConflict, calls.ReasonPrivateRoomCamera), status: http.StatusConflict, body: `{"error":"conflict","reason":"private_room_camera"}`},
			"a revision somebody else moved":         {err: refuse(calls.ErrConflict, calls.ReasonPrivateRoomRevision), status: http.StatusConflict, body: `{"error":"conflict","reason":"private_room_revision_conflict"}`},
			"a request id reused for another room":   {err: refuse(calls.ErrConflict, calls.ReasonPrivateRoomRequest), status: http.StatusConflict, body: `{"error":"conflict","reason":"private_room_request_conflict"}`},
			"a room whose visit is open":             {err: refuse(calls.ErrConflict, calls.ReasonPrivateRoomOpen), status: http.StatusConflict, body: `{"error":"conflict","reason":"private_room_open"}`},
			"a request that is not one of the three": {err: fmtWrap(calls.ErrInvalid, "a private room request is list, save or remove"), status: http.StatusBadRequest, body: `{"error":"invalid"}`},
			"no session the service honours":         {err: calls.ErrNoSession, status: http.StatusUnauthorized, body: `{"error":"no_session"}`},
		} {
			t.Run(name, func(t *testing.T) {
				rig, svc := privateRoomRig(t)
				svc.err = tc.err
				rec := rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, rig.secrets.hostSession)
				assertCallsReply(t, rec, tc.status, tc.body)
				require.NotContains(t, rec.Body.String(), "detail")
			})
		}
	})

	t.Run("a private start", func(t *testing.T) {
		for name, tc := range map[string]answer{
			"a session that is not the room's Callkey": stranger,
			"a Passkey check older than five minutes":  {err: refuse(calls.ErrForbidden, calls.ReasonVerificationRequired), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"verification_required"}`},
			"private rooms are off":                    {err: refuse(calls.ErrForbidden, calls.ReasonPrivateRoomsDisabled), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"private_rooms_disabled"}`},
			"a quote made for the room as it was":      {err: refuse(calls.ErrConflict, "quote_expired"), status: http.StatusConflict, body: `{"error":"conflict","reason":"quote_expired"}`},
			"a quote that is not this room's":          {err: refuse(calls.ErrInvalid, "invalid_quote"), status: http.StatusBadRequest, body: `{"error":"invalid","reason":"invalid_quote"}`},
			"the Callkey is in another call": {result: calls.JoinResult{Outcome: calls.OutcomeRefuse, Reason: "key_in_call"},
				status: http.StatusConflict, body: `{"error":"conflict","reason":"key_in_call"}`},
			"a replay of a visit that ended": {err: calls.ErrEnded, status: http.StatusGone, body: `{"error":"ended"}`},
		} {
			t.Run(name, func(t *testing.T) {
				rig := newCallsRig(t)
				rig.svc.refusals["Start"] = callsFakeRefusal{err: tc.err, result: tc.result}
				rec := rig.post("/calls/start", privateStartBody(t), rig.secrets.hostSession)
				assertCallsReply(t, rec, tc.status, tc.body)
				assertNoCallsCookie(t, rec)
			})
		}
	})

	t.Run("a join by room", func(t *testing.T) {
		for name, tc := range map[string]answer{
			"a session that is not the room's Callkey": stranger,
			"no visit of the room is open": {err: refuse(calls.ErrConflict, calls.ReasonRoomClosed), result: calls.JoinResult{Outcome: calls.OutcomeRefuse, Reason: calls.ReasonRoomClosed},
				status: http.StatusConflict, body: `{"error":"conflict","reason":"room_closed"}`},
			"a second device with no fresh Passkey check": {err: refuse(calls.ErrForbidden, calls.ReasonVerificationRequired), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"verification_required"}`},
			"a third owner seat":                          {err: refuse(calls.ErrConflict, "room_full"), status: http.StatusConflict, body: `{"error":"conflict","reason":"room_full"}`},
			"private rooms are off":                       {err: refuse(calls.ErrForbidden, calls.ReasonPrivateRoomsDisabled), status: http.StatusForbidden, body: `{"error":"forbidden","reason":"private_rooms_disabled"}`},
		} {
			t.Run(name, func(t *testing.T) {
				rig := newCallsRig(t)
				rig.svc.refusals["Join"] = callsFakeRefusal{err: tc.err, result: tc.result}
				rec := rig.post("/calls/join", privateJoinBody(t), rig.secrets.hostSession)
				assertCallsReply(t, rec, tc.status, tc.body)
				// The session the owner brought is theirs still: a refused join takes back nothing.
				assertNoCallsCookie(t, rec)
			})
		}
	})

	// What a private call refuses a host seat: the reason is the same on every control.
	t.Run("a host control a private call does not have", func(t *testing.T) {
		private := refuse(calls.ErrForbidden, calls.ReasonPrivateRoom)
		const want = `{"error":"forbidden","reason":"private_room"}`
		for name, tc := range map[string]struct{ op, path, body string }{
			"unlock":          {"Host", "/calls/host", `{"action":"unlock"}`},
			"admit":           {"Host", "/calls/host", `{"action":"admit","seat":"seat2"}`},
			"link recovery":   {"InvitationLink", "/calls/host", `{"action":"invitation_link","identity":"` + strings.Repeat("a", calls.MediaIdentityBytes*8/5) + `"}`},
			"booking a visit": {"Schedule", "/calls/schedule", callsScheduleBody},
		} {
			t.Run(name, func(t *testing.T) {
				rig := newCallsRig(t)
				rig.svc.refusals[tc.op] = callsFakeRefusal{err: private}
				rec := rig.post(tc.path, tc.body, rig.secrets.hostSession)
				assertCallsReply(t, rec, http.StatusForbidden, want)
				require.NotContains(t, rec.Body.String(), rig.secrets.guestLink)
			})
		}
	})
}

// ---------------------------------------------------------------------------
// no token
// ---------------------------------------------------------------------------

// NO ANSWER FOR A PRIVATE CALL CARRIES A LINK'S TOKEN. Every reply the private room
// bodies of this step can produce is collected from a service that hands back the
// call's two link tokens wherever its types let it, and none of them holds either
// secret, a key that would carry one, or a link built from one. The media pass in an
// admission is not a link: it is the short-lived pass of the seat the reply is for.
func TestNoAnswerForAPrivateCallCarriesALinkToken(t *testing.T) {
	rig, svc := privateRoomRig(t)
	svc.result.Rooms = []calls.PrivateRoomInfo{{ID: privateTestRoom, Name: "Shop floor", Cameras: []calls.ResourceInfo{privateTestCamera()},
		VisitMinutes: 60, Access: "owner", Revision: 1, Open: true, CallID: callsTestRoomID, UpdatedAt: callsT0}}
	svc.room = &calls.PrivateRoomCall{ID: privateTestRoom, Name: "Shop floor", Access: "owner", Cameras: []calls.ResourceInfo{privateTestCamera()}, LiveCameraID: "cam1", LiveCameraLabel: "Door"}
	svc.quote = &calls.CallQuote{CallConfiguration: calls.PrivateVisitConfiguration(1, 60, false), PrivateRoomID: privateTestRoom, QuoteID: "quote-1"}

	cookie := rig.secrets.hostSession
	replies := map[string]*httptest.ResponseRecorder{
		"the list":   rig.post("/calls/workflows", `{"privateRoom":{"action":"list"}}`, cookie),
		"a save":     rig.post("/calls/workflows", `{"privateRoom":{"action":"save","requestId":"request-00000001","room":{"name":"Shop floor"}}}`, cookie),
		"a remove":   rig.post("/calls/workflows", `{"privateRoom":{"action":"remove","id":"`+privateTestRoom+`","expectedRevision":1}}`, cookie),
		"the quote":  rig.post("/calls/account", `{"action":"quote_call","accountId":"account-1","privateRoomId":"`+privateTestRoom+`"}`, cookie),
		"the start":  rig.post("/calls/start", privateStartBody(t), cookie),
		"the status": rig.get("/calls/session", cookie),
	}
	// The join's answer is the service's own admission, set after the start so that the
	// start above ran the fake's default, which answers both link tokens.
	rig.svc.refusals["Join"] = callsFakeRefusal{result: rig.svc.admission(true)}
	replies["the join"] = rig.post("/calls/join", privateJoinBody(t), cookie)
	// A refused start and a refused join say no more than their reason.
	rig.svc.refusals["Start"] = callsFakeRefusal{err: calls.Refuse(calls.ErrForbidden, calls.ReasonVerificationRequired, "verify again")}
	replies["a refused start"] = rig.post("/calls/start", privateStartBody(t), cookie)
	rig.svc.refusals["Join"] = callsFakeRefusal{err: calls.Refuse(calls.ErrConflict, calls.ReasonRoomClosed, "the room is not open now")}
	replies["a refused join"] = rig.post("/calls/join", privateJoinBody(t), cookie)

	require.Len(t, replies, 9)
	for name, rec := range replies {
		body := rec.Body.String()
		require.NotEmpty(t, body, name)
		for _, secret := range []string{rig.secrets.guestLink, rig.secrets.hostLink, rig.secrets.key, rig.secrets.hostSession} {
			require.NotContains(t, body, secret, "%s carries a secret", name)
		}
		for _, key := range []string{"guestToken", "hostToken", "guestLink", "hostLink", "familyToken", `"token"`, `"code"`, "#j=", "streamKey"} {
			require.NotContains(t, body, key, "%s has a place for a link's token", name)
		}
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"), name)
		assertNoCallsCookie(t, rec)
	}
	// The start that ran the fake's default was handed both tokens by the service and
	// answered neither, which is the case the loop above would not otherwise prove.
	require.Equal(t, http.StatusOK, replies["the start"].Code)
	require.JSONEq(t, `{"id":"room1"}`, string(mustField(t, replies["the start"].Body.Bytes(), "call")))
}

func mustField(t *testing.T, raw []byte, field string) json.RawMessage {
	t.Helper()
	var reply map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &reply))
	value, ok := reply[field]
	require.True(t, ok, "the reply has no %q: %s", field, raw)
	return value
}
