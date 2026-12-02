package server

import (
	"context"
	"github.com/znasllc-io/memql/component/calls"
	"net/http"
)

type CallsWorkflowService interface {
	Workflow(context.Context, calls.SiteRef, string, calls.WorkflowRequest) (calls.WorkflowResult, error)
	Resource(context.Context, calls.SiteRef, string, calls.ResourceRequest) (calls.ResourceResult, error)
	Invite(context.Context, calls.Session, calls.InviteRequest) (calls.InviteResult, error)
}

// CallsPrivateRoomService is the calls service's saved private rooms: a Callkey's own
// signed-in session lists, saves and removes them (integrations/calls private_rooms.go).
// Optional, as the resource watch is: an embedder without it answers the one 404.
type CallsPrivateRoomService interface {
	PrivateRoom(context.Context, calls.SiteRef, string, calls.PrivateRoomRequest) (calls.PrivateRoomResult, error)
}

// One narrow product route serves both human capabilities; it never dispatches
// arbitrary engine actions. Machine credentials are accepted only on /agent.
//
// A PRIVATE ROOM REQUEST IS THE ROUTE'S FIFTH TYPED REQUEST, and not a new route (design
// record memql-callkey 2026-12-01-private-rooms, "Routes and contracts"): exactly one of
// the five is present in a body, the strict decoder refuses any other field, and the
// service decides who may act. It rides the route's existing cap and its session check.
func (h *callsHandler) serveWorkflow(w http.ResponseWriter, r *http.Request, c callsCall) {
	svc, ok := h.svc.(CallsWorkflowService)
	if !ok {
		h.refuse(w, c, errCallsNotHere, calls.JoinResult{})
		return
	}
	if !h.requireSession(w, c) {
		return
	}
	var req struct {
		ResourceWatch *struct {
			Cursor string `json:"cursor"`
		} `json:"resourceWatch,omitempty"`
		Invitation  *calls.InviteRequest      `json:"invitation,omitempty"`
		Workflow    *calls.WorkflowRequest    `json:"workflow,omitempty"`
		Resource    *calls.ResourceRequest    `json:"resource,omitempty"`
		PrivateRoom *calls.PrivateRoomRequest `json:"privateRoom,omitempty"`
	}
	if !h.decode(w, r, c, &req) {
		return
	}
	count := 0
	if req.Workflow != nil {
		count++
	}
	if req.Resource != nil {
		count++
	}
	if req.Invitation != nil {
		count++
	}
	if req.ResourceWatch != nil {
		count++
	}
	if req.PrivateRoom != nil {
		count++
	}
	if count != 1 {
		h.refuse(w, c, calls.ErrInvalid, calls.JoinResult{})
		return
	}
	if !h.resolveSite(w, r, &c) {
		return
	}
	var result any
	var err error
	if req.ResourceWatch != nil {
		watcher, available := h.svc.(interface {
			WatchResources(context.Context, calls.Session, string) (calls.ResourceWatchResult, error)
		})
		if !available {
			h.refuse(w, c, errCallsNotHere, calls.JoinResult{})
			return
		}
		result, err = watcher.WatchResources(r.Context(), c.session(), req.ResourceWatch.Cursor)
	} else if req.PrivateRoom != nil {
		rooms, available := h.svc.(CallsPrivateRoomService)
		if !available {
			h.refuse(w, c, errCallsNotHere, calls.JoinResult{})
			return
		}
		result, err = rooms.PrivateRoom(r.Context(), c.site, c.cookie.token, *req.PrivateRoom)
	} else if req.Invitation != nil {
		result, err = svc.Invite(r.Context(), c.session(), *req.Invitation)
	} else if req.Workflow != nil {
		result, err = svc.Workflow(r.Context(), c.site, c.cookie.token, *req.Workflow)
	} else {
		result, err = svc.Resource(r.Context(), c.site, c.cookie.token, *req.Resource)
	}
	if err != nil {
		h.refuse(w, c, err, calls.JoinResult{})
		return
	}
	h.write(w, http.StatusOK, result)
}
