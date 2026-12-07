package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/znasllc-io/memql/component/auth"
)

// AccessTokenClaims is the JWT payload identity issues for every
// successful login. Keep this stable — every node in the cluster
// validates against this exact shape.
//
// Conventions:
//
//	sub          v1:identity:user.id (canonical user identifier)
//	email        the user's primary email at time of issue
//	name         display name (best-effort)
//	given_name   first name (OIDC-style claim) — the product profile
//	             shows this as "First name". Empty when the user row
//	             doesn't carry it yet.
//	family_name  last name (OIDC-style claim) — same lifecycle as
//	             given_name.
//	role         cluster-wide role: owner / admin / developer / writer / reader.
//	             external users have empty role here; their scoping
//	             lives in `partitions`.
//	internal     true if the user's email matched an internal-domain
//	             entry at registration. UI surfaces use this for the
//	             "employee" / "external" distinction.
//	partitions   per-partition role grants. Map of partition name to
//	             role. Cluster owners have empty map (they bypass
//	             the ACL check entirely).
//	jti          unique token id, useful for the future "blacklist
//	             this specific token" capability if we ever need it.
//	sid          v1:identity:authSession.id — every refresh keeps the
//	             same sid, so it is how a session is found: the check
//	             that a session is not revoked reads the row by it, for
//	             every token of the session. The first token carries the
//	             bare id; a refreshed one carries the id as the row reads
//	             back (canonical). Both resolve, and code that compares
//	             two of them compares their short ids.
//	revocation_epoch  monotonically-increasing per-user counter snapshot
//	             at issue time. Every node refuses a JWT whose claim is
//	             below the user's current revocationEpoch row value. The
//	             store raises the row on any change of the person's role,
//	             which invalidates every prior token: at once for a new
//	             stream, an HTTP request and an in-stream rotation, and at
//	             its next re-check for a stream that is already open. See
//	             memql#106 and verifier/standing.go.
type AccessTokenClaims struct {
	WorkScope       string            `json:"work_scope,omitempty"`
	Email           string            `json:"email,omitempty"`
	Name            string            `json:"name,omitempty"`
	GivenName       string            `json:"given_name,omitempty"`
	FamilyName      string            `json:"family_name,omitempty"`
	Role            string            `json:"role,omitempty"`
	Internal        bool              `json:"internal,omitempty"`
	Partitions      map[string]string `json:"partitions,omitempty"`
	SessionId       string            `json:"sid,omitempty"`
	RevocationEpoch int64             `json:"revocation_epoch,omitempty"`
	// Class identifies the credential family the JWT was minted for:
	// "user" (magic-link / OAuth interactive sessions; default when
	// the claim is omitted, for backwards compatibility) or "node"
	// (cluster-internal binary; minted via IssueNodeAccessToken).
	// Surface-pinned filters (NodeService.Stream requires
	// class="node"; the cockpit's user-facing surfaces reject
	// class="node") read this to keep cross-class tokens off the
	// wrong wire. See #105.
	Class string `json:"class,omitempty"`
	// NodeId binds a class="node" token to a specific v1:cluster:node.id.
	// The NodeService interceptor cross-checks NodeHello.NodeId
	// against this value -- a token minted for nodeId=A cannot drive
	// a stream that announces nodeId=B. Empty for any other class.
	NodeId string `json:"node_id,omitempty"`
	// NodeType is the build-tag-derived role the node binary serves
	// ("bff", "voice", "cognition", "agent", "planner", "workbench").
	// Cross-checked against NodeHello.NodeType the same way as
	// NodeId. Empty for any other class.
	NodeType string `json:"node_type,omitempty"`
	// RoleCeiling caps the effective role a class="badge" grant token
	// resolves to (memql#2513). Stamped at grant time from the
	// terminal's own role; the identity resolver clamps the operator's
	// row-resolved role to at most this value (auth.RoleAtMost), so a
	// privileged operator badging into a low-privilege kiosk never
	// elevates the stream. Empty for every other class.
	RoleCeiling string `json:"role_ceiling,omitempty"`

	jwt.RegisteredClaims
}

// Class string constants for the `class` claim. Centralized so
// callers don't sprinkle bare string literals through the codebase.
const (
	// ClassUser is the default class for human-driven sessions
	// (magic-link, OAuth refresh). Empty class claim is treated as
	// ClassUser for backward compatibility.
	ClassUser = "user"
	// ClassNode marks a cluster-internal node service-account token
	// (#105). NodeService.Stream rejects every other class.
	ClassNode = "node"
	// ClassServiceAccount marks a machine identity for automation /
	// synthetic checks (#691, deployment-v2 Phase 3). MemqlService.Stream's
	// service-account interceptor admits this class via the existing JWKS
	// per-node verifier (NO DB lookup -- unlike a PAT, which only verifies on
	// the identity node) and pins the call to a read/query surface
	// (ExecuteQuery / AgentGenerateTurn / Subscribe + control frames). It can
	// NOT mint credentials, manage identities, create delegations/worker-
	// tokens, or send invites. This is the credential the in-cluster deploy
	// gate (AnalysisTemplate) uses for its authenticated query; PATs stay the
	// human-CLI credential.
	ClassServiceAccount = "service_account"
	// ClassAppSession marks a delegated app run's UTCP back-channel
	// credential (memql#4857). It is NOT ClassServiceAccount, and the
	// distinction is the whole point of the class existing.
	//
	// Every other machine class names a MACHINE: a node token's subject is a
	// binary, a voice-agent token's is a process, an ordinary
	// service-account's is whatever automation holds it. This one's `sub` is
	// a HUMAN USER's id, because that is what makes row authz apply to a
	// delegated app exactly as it applies to that person's browser -- the
	// entire security story of the local-apps back-channel.
	//
	// It used to be minted AS ClassServiceAccount, and the collapse cost the
	// cluster a real capability: component/server/http_access.go pins every
	// non-user class off the Library's byte routes, correctly, because
	// resolving an actor for a machine subject would invent a person to own
	// the bytes. With one name for two things that rule could not be stated
	// for one and not the other, so the cockpit's Library pull and push 401'd
	// against a credential the design says is the user's own.
	//
	// The gRPC read/query surface pin applies to this class exactly as it
	// does to ClassServiceAccount -- narrower reach, not wider. What it buys
	// is the ability to SAY which of the two a route means.
	ClassAppSession = "app_session"
	// ClassBadge marks a short-lived shared-terminal operator grant
	// (memql#2513): a registered badge/device id presented at an
	// already-authenticated terminal exchanges (POST /auth/badge/grant)
	// into this token so writes during the operator's window carry
	// their identity. sub = the OPERATOR's v1:identity:user id; the
	// role_ceiling claim (stamped from the terminal's own role at grant
	// time) caps the resolved AccessContext role so badging in never
	// elevates the terminal's privileges; the per-envelope expiry gate
	// on streamSession stops an expired grant from continuing to act as
	// the operator mid-stream. NOT named "operator" -- that scheme is
	// taken by the MEMQL_MASTER_KEY Authorization: Operator path.
	ClassBadge = "badge"
)

// JWTIssuer mints access tokens. Wraps a KeyManager for signing-key
// material plus a Config for issuer / audience / TTL.
type JWTIssuer struct {
	keys     *KeyManager
	issuer   string
	audience string
	ttl      time.Duration
}

// NewJWTIssuer builds a JWTIssuer rooted at the given key manager
// and config. Returns an error if config doesn't have a usable issuer
// or audience.
func NewJWTIssuer(km *KeyManager, cfg Config) (*JWTIssuer, error) {
	if km == nil {
		return nil, errors.New("identity: nil KeyManager")
	}
	if cfg.BaseURL == "" {
		return nil, errors.New("identity: cfg.BaseURL required for JWT issuer (sets the iss claim)")
	}
	if cfg.JWTAudience == "" {
		return nil, errors.New("identity: cfg.JWTAudience required for JWT issuer")
	}
	ttl := cfg.AccessTokenTTL
	if ttl <= 0 {
		ttl = time.Duration(DefaultAccessTokenTTLSeconds) * time.Second
	}
	return &JWTIssuer{
		keys:     km,
		issuer:   cfg.BaseURL,
		audience: cfg.JWTAudience,
		ttl:      ttl,
	}, nil
}

// IssueInput is the per-call payload for IssueAccessToken. Caller
// supplies the user identity; the issuer fills in iat/exp/iss/aud/jti.
type IssueInput struct {
	WorkScope       string
	UserId          string
	Email           string
	Name            string
	GivenName       string
	FamilyName      string
	Role            string
	Internal        bool
	Partitions      map[string]string
	SessionId       string
	RevocationEpoch int64
	// Class identifies the credential family this token is being
	// minted for. Defaults to ClassUser when empty -- existing
	// magic-link / OAuth-refresh mint sites don't need to set this
	// explicitly; node-token mints (IssueNodeAccessToken) stamp
	// ClassNode + the node id / type fields below.
	Class    string
	NodeId   string
	NodeType string
	// TTLOverride is the per-call access-token lifetime. When > 0,
	// it replaces the issuer's boot-time default for THIS issuance
	// only. The HTTP handlers read the runtime-tunable value from
	// ClusterSettings (LiveTokenSettings.AccessTokenTTL) and pass
	// it through here so admin-edited TTLs apply on the next mint
	// without an identity restart. 0 = use the issuer default.
	TTLOverride time.Duration
}

// IssueAccessToken signs a fresh JWT for the given input. Returns the
// signed compact-form string plus the absolute expiry time so the
// caller can stamp the right value into v1:identity:authSession.
func (j *JWTIssuer) IssueAccessToken(in IssueInput, now time.Time) (string, time.Time, error) {
	if auth.IsRoleTestUser(in.UserId) {
		return "", time.Time{}, errors.New("identity: test personas cannot acquire login credentials")
	}
	if in.UserId == "" {
		return "", time.Time{}, errors.New("identity: IssueInput.UserId required")
	}
	mat := j.keys.Current()
	if mat == nil {
		return "", time.Time{}, errors.New("identity: no current signing key (was KeyManager.Load() called?)")
	}
	ttl := j.ttl
	if in.TTLOverride > 0 {
		ttl = in.TTLOverride
	}
	expiresAt := now.Add(ttl)

	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: generate jti: %w", err)
	}

	// Normalize the class. Empty / "user" both serialize to the
	// omit-empty case, which keeps existing tokens unchanged. Node
	// tokens carry "node" explicitly + the bound nodeId / nodeType.
	class := strings.TrimSpace(in.Class)
	if class == ClassUser {
		class = ""
	}
	// A SESSION FOR A DEPLOYABLE IS MINTED UNDER AN AUDIENCE OF ITS OWN
	// (auth.WorkAudience has the reason). The destination is taken as
	// given: a value SessionDestination would refuse is refused here, before
	// anything is signed, so identity never issues a token no node accepts.
	audience := j.audience
	if in.WorkScope != "" {
		audience = auth.WorkAudience(j.audience)
	}
	if _, err := auth.SessionDestination([]string{audience}, j.audience, in.WorkScope); err != nil {
		return "", time.Time{}, fmt.Errorf("identity: Work destination %q cannot be issued: %w", in.WorkScope, err)
	}
	claims := AccessTokenClaims{
		WorkScope:       in.WorkScope,
		Email:           in.Email,
		Name:            in.Name,
		GivenName:       in.GivenName,
		FamilyName:      in.FamilyName,
		Role:            in.Role,
		Internal:        in.Internal,
		Partitions:      in.Partitions,
		SessionId:       in.SessionId,
		RevocationEpoch: in.RevocationEpoch,
		Class:           class,
		NodeId:          in.NodeId,
		NodeType:        in.NodeType,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.issuer,
			Subject:   in.UserId,
			Audience:  jwt.ClaimStrings{audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        jti,
		},
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = mat.KID

	signed, err := tok.SignedString(mat.Private)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: sign access token: %w", err)
	}
	return signed, expiresAt, nil
}

// VerifyAccessToken verifies a token this issuer signed AS A MEMQL OS
// SESSION, and refuses every other. It is what identity's own routes ask of a
// bearer: the sign-in pages, the device approval, personal access tokens,
// machine pairing, passkey enrolment, the admin pages.
//
// A SESSION FOR A DEPLOYABLE IS REFUSED HERE, by its audience. Every one of
// those routes acts for the person across the whole installation (it mints a
// code for any client, a passkey, a token), so a deployable's token accepted
// here was exchanged for a MemQL OS one in two requests. The refusal is in
// the one function they all call so that a route added later has it without
// being told to. The route that does serve a deployable asks
// VerifyWorkAccessToken, by name.
// Tests: TestADeployableSessionIsItsOwnKindOfToken,
// TestEveryIdentityBearerRouteRefusesADeployableSession.
//
// Strict checks: signature with the kid'd key, iss match, aud match,
// exp/nbf bounds, EdDSA algorithm only (downgrade-attack-proof).
func (j *JWTIssuer) VerifyAccessToken(raw string, now time.Time) (*AccessTokenClaims, error) {
	claims, err := j.verifySigned(raw, now)
	if err != nil {
		return nil, err
	}
	if claims.WorkScope != "" {
		return nil, errors.New("this token is a session for a deployable, not for MemQL OS")
	}
	return claims, nil
}

// VerifyWorkAccessToken verifies a token this issuer signed AS A SESSION FOR
// A DEPLOYABLE and refuses a MemQL OS one. The caller still has to hold the
// destination in the claims to the address the request came from; this only
// says the token is of that kind.
func (j *JWTIssuer) VerifyWorkAccessToken(raw string, now time.Time) (*AccessTokenClaims, error) {
	claims, err := j.verifySigned(raw, now)
	if err != nil {
		return nil, err
	}
	if claims.WorkScope == "" {
		return nil, errors.New("this token is a MemQL OS session, not a session for a deployable")
	}
	return claims, nil
}

// verifySigned validates the signature, issuer, time bounds and audience, and
// holds the audience to the destination claim (auth.SessionDestination).
// It returns a token of either kind; the two exported methods each take one.
func (j *JWTIssuer) verifySigned(raw string, now time.Time) (*AccessTokenClaims, error) {
	parsed, err := jwt.ParseWithClaims(raw, &AccessTokenClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodEd25519); !ok {
			return nil, fmt.Errorf("unexpected signing method %v (expected EdDSA)", t.Method.Alg())
		}
		kidIface, ok := t.Header["kid"]
		if !ok {
			return nil, errors.New("missing kid header")
		}
		kid, ok := kidIface.(string)
		if !ok {
			return nil, errors.New("kid header is not a string")
		}
		// Try current then previous (overlap window).
		if cur := j.keys.Current(); cur != nil && cur.KID == kid {
			return ed25519.PublicKey(cur.Public), nil
		}
		if prev := j.keys.Previous(); prev != nil && prev.KID == kid {
			return ed25519.PublicKey(prev.Public), nil
		}
		return nil, fmt.Errorf("unknown kid %q", kid)
	},
		jwt.WithIssuer(j.issuer),
		jwt.WithAudience(j.audience, auth.WorkAudience(j.audience)),
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithLeeway(30*time.Second),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	if err != nil {
		return nil, err
	}
	if !parsed.Valid {
		return nil, errors.New("token marked invalid by parser")
	}
	claims, ok := parsed.Claims.(*AccessTokenClaims)
	if !ok {
		return nil, errors.New("unexpected claims type")
	}
	if _, err := auth.SessionDestination(claims.Audience, j.audience, claims.WorkScope); err != nil {
		return nil, err
	}
	return claims, nil
}

// NodeIssueInput is the per-call payload for IssueNodeAccessToken.
// Node tokens authenticate cluster-internal binaries on
// NodeService.Stream and carry no human-directory fields.
//
// Subject (the JWT `sub` claim) is the v1:identity:identity row id
// of the node_token credential -- NOT a v1:identity:user.id. The
// NodeService interceptor reads the bound NodeId / NodeType from
// the class-specific claims (NOT from sub).
//
// TTL: defaults to identity.DefaultNodeTokenTTLSeconds when zero.
// There's no refresh-token path for node tokens; ops rotates them
// out-of-band by minting a fresh one and restarting the target
// binary with the new MEMQL_NODE_TOKEN.
type NodeIssueInput struct {
	// IdentityId is the v1:identity:identity row carrying the
	// node_token credential. Used as the JWT subject so admin
	// tooling can correlate the token back to its credential row
	// for revoke / rotate.
	IdentityId string
	// NodeId is the v1:cluster:node row id the token binds to.
	// Stamped onto the `node_id` claim; the NodeService interceptor
	// cross-checks NodeHello.NodeId against it.
	NodeId string
	// NodeType is the build-tag-derived role ("bff", "voice",
	// "cognition", "agent", "planner", "workbench"). Stamped onto
	// the `node_type` claim; cross-checked against NodeHello.NodeType.
	NodeType string
	// TTLOverride is the per-call lifetime. Zero falls back to
	// DefaultNodeTokenTTLSeconds.
	TTLOverride time.Duration
}

// IssueNodeAccessToken mints a class="node" JWT bound to the given
// v1:identity:identity row + v1:cluster:node id + node type. Same
// signing-key material as the user-token path -- the verifier
// validates both with the same JWKS-published EdDSA key.
func (j *JWTIssuer) IssueNodeAccessToken(in NodeIssueInput, now time.Time) (string, time.Time, error) {
	if strings.TrimSpace(in.IdentityId) == "" {
		return "", time.Time{}, errors.New("identity: NodeIssueInput.IdentityId required")
	}
	if strings.TrimSpace(in.NodeId) == "" {
		return "", time.Time{}, errors.New("identity: NodeIssueInput.NodeId required")
	}
	if strings.TrimSpace(in.NodeType) == "" {
		return "", time.Time{}, errors.New("identity: NodeIssueInput.NodeType required")
	}
	mat := j.keys.Current()
	if mat == nil {
		return "", time.Time{}, errors.New("identity: no current signing key (was KeyManager.Load() called?)")
	}
	ttl := in.TTLOverride
	if ttl <= 0 {
		ttl = time.Duration(DefaultNodeTokenTTLSeconds) * time.Second
	}
	expiresAt := now.Add(ttl)
	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: generate jti: %w", err)
	}
	claims := AccessTokenClaims{
		Class:    ClassNode,
		NodeId:   in.NodeId,
		NodeType: in.NodeType,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.issuer,
			Subject:   in.IdentityId,
			Audience:  jwt.ClaimStrings{j.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        jti,
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = mat.KID
	signed, err := tok.SignedString(mat.Private)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: sign node access token: %w", err)
	}
	return signed, expiresAt, nil
}

// ServiceAccountIssueInput is the per-call payload for
// IssueServiceAccountAccessToken (#691, deployment-v2 Phase 3). The token
// authenticates a machine identity (the in-cluster deploy gate / automation)
// on MemqlService.Stream via the existing JWKS verifier; the service-account
// interceptor pins the surface to a read/query message set.
type ServiceAccountIssueInput struct {
	// Subject is the JWT `sub` -- a stable machine-principal id (e.g.
	// "system:deploy-gate"). Unlike the voice-agent path this is NOT required
	// to be a persisted v1:identity:identity row: the verify path is DB-free
	// (JWKS only), and the token is short-lived + rotatable, so revoke = expiry
	// / signing-key rotation. Audit attributes traffic by this subject + label.
	Subject string
	// Label is an operator-chosen instance label (e.g. "deploy-gate-staging")
	// stamped onto the NodeId claim slot for audit attribution (mirrors the
	// voice-agent InstanceId convention).
	Label string
	// TTLOverride is the per-call lifetime. Zero falls back to
	// DefaultServiceAccountTokenTTLSeconds (short by design).
	TTLOverride time.Duration
}

// IssueAppSessionAccessToken mints a class="app_session" JWT for a delegated
// app run's back-channel (memql#4857). Same shape as the service-account
// mint below and deliberately sharing its body -- the ONLY difference is the
// class claim, and two copies of this would drift on the next field added.
//
// The caller is responsible for the four narrowings the class does not carry
// on its own (the named user must exist, the TTL is capped, the surface stays
// pinned, the session id is the label); see mintAppSessionCredential.
func (j *JWTIssuer) IssueAppSessionAccessToken(in ServiceAccountIssueInput, now time.Time) (string, time.Time, error) {
	return j.issueLabelledAccessToken(ClassAppSession, in, now)
}

// IssueServiceAccountAccessToken mints a class="service_account" JWT for a
// machine principal (#691). The per-node JWKS verifier on the BFF/mesh admits
// it with no DB lookup; the service-account interceptor pins it to the
// read/query surface. Short-lived + rotatable; there is no refresh path.
func (j *JWTIssuer) IssueServiceAccountAccessToken(in ServiceAccountIssueInput, now time.Time) (string, time.Time, error) {
	return j.issueLabelledAccessToken(ClassServiceAccount, in, now)
}

// issueLabelledAccessToken is the body both labelled machine mints share.
// `class` is the only thing that varies between them.
func (j *JWTIssuer) issueLabelledAccessToken(class string, in ServiceAccountIssueInput, now time.Time) (string, time.Time, error) {
	if auth.IsRoleTestUser(in.Subject) {
		return "", time.Time{}, errors.New("identity: test personas cannot acquire login credentials")
	}
	if strings.TrimSpace(in.Subject) == "" {
		return "", time.Time{}, errors.New("identity: ServiceAccountIssueInput.Subject required")
	}
	if strings.TrimSpace(in.Label) == "" {
		return "", time.Time{}, errors.New("identity: ServiceAccountIssueInput.Label required")
	}
	mat := j.keys.Current()
	if mat == nil {
		return "", time.Time{}, errors.New("identity: no current signing key (was KeyManager.Load() called?)")
	}
	ttl := in.TTLOverride
	if ttl <= 0 {
		ttl = time.Duration(DefaultServiceAccountTokenTTLSeconds) * time.Second
	}
	expiresAt := now.Add(ttl)
	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: generate jti: %w", err)
	}
	// Reuse the NodeId claim slot for the label (same convention the
	// voice-agent path uses); the verifier reads it without interpretation and
	// the interceptor uses it for audit logging.
	claims := AccessTokenClaims{
		Class:  class,
		NodeId: in.Label,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.issuer,
			Subject:   in.Subject,
			Audience:  jwt.ClaimStrings{j.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        jti,
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = mat.KID
	signed, err := tok.SignedString(mat.Private)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: sign service-account access token: %w", err)
	}
	return signed, expiresAt, nil
}

// BadgeGrantIssueInput is the per-call payload for
// IssueBadgeGrantToken (memql#2513): the short-lived shared-terminal
// operator grant minted by POST /auth/badge/grant.
type BadgeGrantIssueInput struct {
	// UserId is the OPERATOR's v1:identity:user id (the badge row's
	// owner). Becomes the JWT sub, and therefore actor.userId for
	// every write during the operator's window.
	UserId string
	// RoleCeiling is the terminal's own role at grant time. The
	// identity resolver clamps the operator's row-resolved role to at
	// most this value, so the grant is attribution-grade: it never
	// elevates the terminal's privileges. Required.
	RoleCeiling string
	// BadgeIdentityId is the v1:identity:identity row id of the badge
	// that authorized this grant, stamped onto the NodeId claim slot
	// for audit attribution (the same slot-reuse convention the
	// voice-agent + service-account paths follow).
	BadgeIdentityId string
	// TTLOverride is the per-call lifetime. Zero falls back to
	// DefaultBadgeGrantTTLSeconds (short by design -- the grant covers
	// one operator window, renewed by instant re-tap).
	TTLOverride time.Duration
}

// IssueBadgeGrantToken mints a class="badge" JWT for a shared-terminal
// operator window (memql#2513). Verifies on every node via the
// standard JWKS path -- no DB lookup -- so bff/gRPC/WS all resolve
// actor.userId to the operator with zero engine changes. There is no
// refresh path: renewal is a fresh badge tap.
func (j *JWTIssuer) IssueBadgeGrantToken(in BadgeGrantIssueInput, now time.Time) (string, time.Time, error) {
	if auth.IsRoleTestUser(in.UserId) {
		return "", time.Time{}, errors.New("identity: test personas cannot acquire login credentials")
	}
	if strings.TrimSpace(in.UserId) == "" {
		return "", time.Time{}, errors.New("identity: BadgeGrantIssueInput.UserId required")
	}
	if strings.TrimSpace(in.RoleCeiling) == "" {
		return "", time.Time{}, errors.New("identity: BadgeGrantIssueInput.RoleCeiling required")
	}
	mat := j.keys.Current()
	if mat == nil {
		return "", time.Time{}, errors.New("identity: no current signing key (was KeyManager.Load() called?)")
	}
	ttl := in.TTLOverride
	if ttl <= 0 {
		ttl = time.Duration(DefaultBadgeGrantTTLSeconds) * time.Second
	}
	expiresAt := now.Add(ttl)
	jti, err := newJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: generate jti: %w", err)
	}
	claims := AccessTokenClaims{
		Class:       ClassBadge,
		NodeId:      strings.TrimSpace(in.BadgeIdentityId),
		RoleCeiling: strings.TrimSpace(in.RoleCeiling),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    j.issuer,
			Subject:   strings.TrimSpace(in.UserId),
			Audience:  jwt.ClaimStrings{j.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        jti,
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = mat.KID
	signed, err := tok.SignedString(mat.Private)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("identity: sign badge grant token: %w", err)
	}
	return signed, expiresAt, nil
}

// newJTI returns a 128-bit random hex id suitable for the JWT `jti`
// claim.
func newJTI() (string, error) {
	const jtiBytes = 16
	buf := make([]byte, jtiBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", buf), nil
}
