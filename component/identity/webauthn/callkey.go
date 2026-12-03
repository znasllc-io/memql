package webauthn

import (
	"io"
	"strings"
	"time"

	gowebauthn "github.com/go-webauthn/webauthn/webauthn"
)

// CallkeyHandoff stays in the cluster's one-use challenge store. Only the
// approved origin, action and key label are presented on the OS consent page.
// VerifierHash binds redemption to the initiating Callkey tab.
type CallkeyHandoff struct {
	SelectionLinks                                                    []string
	Origin, Action, KeyLabel, UserID                                  string
	SiteID, SiteOwnerID, KeyID, SessionID, CredentialID, VerifierHash string
	Deadline                                                          time.Time
}

// Only these handoff handles cross RPs. Their namespace is separate from
// every WebAuthn challenge; assertions remain in their issuing RP's scope.
func (c *Ceremony) callkeyHandles() ChallengeStore {
	store := *c.challenges
	store.scope = "memql.callkey.handoff.v1"
	return store
}

func (c *Ceremony) issueCallkey(tag string, h CallkeyHandoff) (string, error) {
	s := c.callkeyHandles()
	if !h.Deadline.After(s.now()) {
		return "", ErrChallengeExpired
	}
	handle, _, err := s.put(ChallengeEntry{Ceremony: tag, Session: &gowebauthn.SessionData{}, Callkey: &h})
	return handle, err
}

func (c *Ceremony) takeCallkey(tag, handle string) (CallkeyHandoff, error) {
	s := c.callkeyHandles()
	entry, err := s.Take(handle, tag)
	if err != nil {
		return CallkeyHandoff{}, err
	}
	if entry.Callkey == nil || !entry.Callkey.Deadline.After(s.now()) {
		return CallkeyHandoff{}, ErrChallengeExpired
	}
	return *entry.Callkey, nil
}

func (c *Ceremony) StartCallkeyRequest(h CallkeyHandoff) (string, error) {
	h.Deadline = c.challenges.now().UTC().Add(c.challenges.TTL())
	return c.issueCallkey("callkey.request", h)
}

func (c *Ceremony) BeginCallkeyApproval(requestID, userID string) (*LoginChallenge, CallkeyHandoff, error) {
	h, err := c.takeCallkey("callkey.request", requestID)
	if err != nil {
		return nil, h, err
	}
	userID = platformSubject(userID)
	if userID == "" {
		return nil, h, ErrChallengeUserMismatch
	}
	h.UserID = userID
	challenge, err := c.beginAssertion(ChallengeEntry{Ceremony: "callkey.approval", UserId: userID, Callkey: &h})
	return challenge, h, err
}

// Compare only the two canonical representations that platform identity accepts.
func platformSubject(id string) string {
	bare := strings.TrimPrefix(id, "v1:identity:user:")
	if strings.Contains(bare, ":") || strings.TrimSpace(bare) != bare {
		return ""
	}
	return bare
}

func (c *Ceremony) FinishCallkeyApproval(challengeID, userID string, body io.Reader, resolve CredentialResolver) (*AssertedLogin, CallkeyHandoff, error) {
	entry, err := c.challenges.Take(challengeID, "callkey.approval")
	if err != nil {
		return nil, CallkeyHandoff{}, err
	}
	h := entry.Callkey
	userID = platformSubject(userID)
	if h == nil || userID == "" || h.UserID != userID || entry.UserId != userID || resolve == nil {
		return nil, CallkeyHandoff{}, ErrChallengeUserMismatch
	}
	if !h.Deadline.After(c.challenges.now()) {
		return nil, *h, ErrChallengeExpired
	}
	proof, err := c.verifyAssertion(entry, body, resolve)
	if err != nil {
		return nil, *h, err
	}
	if platformSubject(proof.Row.UserId) != userID {
		return nil, *h, ErrChallengeUserMismatch
	}
	return proof, *h, nil
}

func (c *Ceremony) IssueCallkeyGrant(h CallkeyHandoff) (string, error) {
	return c.issueCallkey("callkey.grant", h)
}
func (c *Ceremony) TakeCallkeyGrant(handle string) (CallkeyHandoff, error) {
	return c.takeCallkey("callkey.grant", handle)
}
func (c *Ceremony) IssueCallkeySelection(h CallkeyHandoff) (string, error) {
	return c.issueCallkey("callkey.select", h)
}
func (c *Ceremony) TakeCallkeySelection(handle string) (CallkeyHandoff, error) {
	return c.takeCallkey("callkey.select", handle)
}
