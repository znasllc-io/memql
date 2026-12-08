// Package inbound implements the engine's inbound-delivery receiver
// (memql#2957): a signature-verifying webhook endpoint that stages
// v1:platform:inboundRequest rows which product DSL then drains with an
// ordinary automation. It is the counterpart to component/outbound --
// outbound is the outbox a product stages and the engine drains, inbound is
// the inbox the engine stages and a product drains. Design and delivery
// contract: docs/internal/design/inbound-delivery-adr.md.
package inbound

import (
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	memqlsync "github.com/znasllc-io/memql/component/memql/sync"
	"github.com/znasllc-io/memql/core/env"
)

const (
	// defaultMaxBodyBytes caps the request body the receiver will read.
	// Anything larger is refused with 413 and no row is staged -- the cap
	// exists so an unauthenticated caller cannot spend the node's memory
	// before the signature check has had a chance to reject it.
	defaultMaxBodyBytes = 262144

	// defaultToleranceSeconds is the replay window for sources that sign a
	// timestamp alongside the body. A captured request older (or newer, for
	// clock skew) than this is refused even when its signature is valid.
	defaultToleranceSeconds = 300
)

// Signature schemes. The engine deliberately carries no vendor table: every
// third party spells the same HMAC-SHA256 differently, so a source names the
// ENCODING it uses and, if it needs one, the literal prefix to strip. That is
// enough for Shopify (base64, bare), GitHub (hex, "sha256=" prefix) and the
// timestamped variants, without a line of vendor code here.
const (
	SchemeHMACSHA256Hex    = "hmac-sha256-hex"
	SchemeHMACSHA256Base64 = "hmac-sha256-base64"
	// SchemeJWTHS256BodySHA256 is a compact JWT, signed HS256 under the shared
	// secret, whose claims carry the body's SHA-256 in standard base64 (`sha256`)
	// beside the usual `iss`, `exp` and `nbf`. The signature covers the claims
	// and the claims cover the body, so the token proves the body without the
	// HMAC being taken over the body itself (verifyJWTBodySHA256).
	//
	// STILL AN ENCODING, NOT A VENDOR. It says how the proof is laid out, the
	// question the two HMAC schemes answer, and names nobody: a LiveKit media
	// server's webhooks are the first sender to use it (the calls capability
	// registers that source, app/transport_inbound.go), and any sender signing a
	// body digest into a JWT is configured the same way. The token carries its
	// own times, so a source using it takes no timestamp header, and the issuer it
	// must name is part of the source's policy (SourceConfig.JWTIssuer).
	SchemeJWTHS256BodySHA256 = "jwt-hs256-body-sha256"
	// SchemeEd25519TimestampBody verifies "<timestamp>|<body>" with an Ed25519 public key.
	SchemeEd25519TimestampBody = "ed25519-timestamp-body"
	// SchemeNone accepts without verifying. It exists for a sender that is
	// already behind another trust boundary (a mesh-internal producer, a
	// gateway that verified upstream) and it must be spelled out per source:
	// an unset scheme is an error, never a silent downgrade to this.
	SchemeNone = "none"
)

// sourceNamePattern bounds a source name to what can appear in a single URL
// path segment and in an env var name. It also guarantees the name is free of
// the NUL byte requestIdFor uses as its separator, which is what makes the
// (source, identityKey) composition injective -- see requestIdFor.
var sourceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// SourceConfig is one allowlisted sender's verification policy, resolved from
// env at construction. The secret lives here and NOWHERE else -- never on the
// staged row, never in a log line, never in an error returned to the caller.
type SourceConfig struct {
	Name string
	// Secret is the shared HMAC key or the encoded public verification key. Required unless Scheme is SchemeNone.
	Secret string
	// Scheme is one of the Scheme* constants.
	Scheme string
	// SignatureHeader carries the sender's signature (e.g. "X-Hub-Signature-256").
	SignatureHeader string
	// SignaturePrefix is stripped from the header value before decoding
	// (e.g. "sha256="). Empty when the sender sends a bare digest.
	SignaturePrefix string
	// TimestampHeader, when set, makes the signed payload "<timestamp>.<body>"
	// and brings the replay window into force. Empty means the sender signs
	// the body alone and replay protection is the product's problem -- which
	// is why dedupeKey exists.
	//
	// A sender using ElementSeparator carries its timestamp INSIDE
	// SignatureHeader; set TimestampHeader to the same header name and name
	// the element in TimestampElement.
	TimestampHeader string
	// ElementSeparator, when set, says the signature header is a list of
	// `key=value` elements rather than a single value -- e.g.
	// `t=1614556800,v1=5257a8...`, where "," is the separator. SignatureElement
	// then names the key carrying the digest and TimestampElement the key
	// carrying the timestamp.
	//
	// WHY THIS IS AN ENCODING AND NOT A VENDOR (memql#3854). The scheme
	// constants above are deliberately encodings, so that a new sender is a
	// config change rather than a release, and the comment on them says so at
	// length. A composite header is the same KIND of fact: it describes how the
	// bytes are laid out, not who sent them. Naming the separator and the two
	// element keys keeps that property -- there is still no vendor table, and
	// the next sender that packs its signature into one header is configured
	// rather than coded.
	//
	// It exists because the alternative was worse. Stripe -- the sender this
	// epic needs -- sends `Stripe-Signature: t=<unix>,v1=<hex>`: one header,
	// both values, and `v1=` is not a leading PREFIX because `t=<unix>,` comes
	// first. So SignaturePrefix cannot reach it, TimestampHeader has no
	// separate header to read, and a source configured as carefully as the
	// documentation allows still refuses every delivery with a flat 401. The
	// only other route was a new HTTP endpoint, which the whole inbound design
	// exists to avoid.
	ElementSeparator string
	// SignatureElement names the element carrying the digest (e.g. "v1").
	// Required when ElementSeparator is set.
	SignatureElement string
	// TimestampElement names the element carrying the timestamp (e.g. "t").
	// Optional: a composite header that carries no timestamp is a sender that
	// signs the body alone.
	TimestampElement string
	// DedupeHeader names the sender's own idempotency key. Empty falls back to
	// the SHA-256 of the body, which collapses byte-identical redeliveries.
	DedupeHeader string
	// ForwardHeaders is an explicit allowlist; credentials are never staged.
	ForwardHeaders []string
	// MaxBodyBytes, when positive, is this source's own cap on the request
	// body, in place of the receiver's Config.MaxBodyBytes. Zero leaves the
	// receiver's in force.
	//
	// IT EXISTS FOR A SENDER WHOSE REAL DELIVERIES OUTGROW THE DEFAULT. A
	// GitHub push payload lists every pushed commit with its changed files, so
	// one push of a long branch is far over 256 KiB: at the default cap the
	// receiver answered it 413, staged nothing, and the run it should have
	// opened never existed. A cap above the default does not give back what the
	// default protects -- what an unauthenticated caller can make the node hold
	// before the signature check runs -- because Handler holds such a body only
	// in one of a bounded number of turns (largeBodyReads).
	MaxBodyBytes int
	// JWTIssuer is the `iss` a SchemeJWTHS256BodySHA256 token must carry: the
	// key the sender signs as. Required by that scheme and meaningless to the
	// others, which refuse it (loadSource). A token that verifies under the
	// secret but names another issuer is refused, because two keys sharing one
	// secret are still two senders, and an empty issuer would match any token
	// that left the claim out.
	JWTIssuer string
	// DiscardBody is a code-registered source's narrow filter for deliveries that
	// must leave no graph row. It runs after signature verification and before
	// delivery identity or staging. Environment configuration cannot install one.
	DiscardBody func(body []byte) bool

	// verifiedBy is the tier that resolved this policy, stamped on the staged
	// row (memql#5795). Unexported on purpose: resolveSource sets it from
	// WHERE it found the policy, and no configuration -- the environment, a
	// registered resolver -- may claim a tier it is not.
	verifiedBy string
}

// Config is the receiver's policy. Deny-by-default in the strongest sense:
// Sources is empty unless an operator lists names in
// MEMQL_INBOUND_SOURCE_ALLOWLIST, and a listed source that does not resolve to
// a usable verification policy is DROPPED rather than admitted unverified.
type Config struct {
	Enabled      bool
	MaxBodyBytes int
	Tolerance    time.Duration
	Sources      map[string]SourceConfig
}

// LoadConfig resolves the receiver policy from the MEMQL_INBOUND_* env vars.
//
// Global:
//
//	MEMQL_INBOUND_ENABLED                      default true
//	MEMQL_INBOUND_SOURCE_ALLOWLIST             comma-separated names; EMPTY = the
//	                                           receiver admits nothing
//	MEMQL_INBOUND_MAX_BODY_BYTES               default 262144
//	MEMQL_INBOUND_TIMESTAMP_TOLERANCE_SECONDS  default 300
//
// Per source <NAME> (uppercased, '-' -> '_'):
//
//	MEMQL_INBOUND_SOURCE_<NAME>_SECRET
//	MEMQL_INBOUND_SOURCE_<NAME>_SIGNATURE_SCHEME   hmac-sha256-hex | hmac-sha256-base64 |
//	                                               jwt-hs256-body-sha256 | ed25519-timestamp-body | none
//	MEMQL_INBOUND_SOURCE_<NAME>_SIGNATURE_HEADER
//	MEMQL_INBOUND_SOURCE_<NAME>_SIGNATURE_PREFIX
//	MEMQL_INBOUND_SOURCE_<NAME>_TIMESTAMP_HEADER
//	MEMQL_INBOUND_SOURCE_<NAME>_DEDUPE_HEADER
//	MEMQL_INBOUND_SOURCE_<NAME>_FORWARD_HEADERS     comma-separated; staged as headersJson
//	MEMQL_INBOUND_SOURCE_<NAME>_ELEMENT_SEPARATOR   e.g. "," for a k=v list header
//	MEMQL_INBOUND_SOURCE_<NAME>_SIGNATURE_ELEMENT   e.g. "v1"
//	MEMQL_INBOUND_SOURCE_<NAME>_TIMESTAMP_ELEMENT   e.g. "t"
//	MEMQL_INBOUND_SOURCE_<NAME>_MAX_BODY_BYTES      this source's own body cap;
//	                                               default MEMQL_INBOUND_MAX_BODY_BYTES
//	MEMQL_INBOUND_SOURCE_<NAME>_JWT_ISSUER          the iss a jwt-hs256-body-sha256 token
//	                                               must name; that scheme only
//
// FORWARD_HEADERS is the only way an ENV source stages delivery metadata: with
// it unset the row carries `headersJson: "{}"`, whatever the sender sent. A
// connector or registered source brings its own list (InboundSource /
// SourceConfig.ForwardHeaders) and reads none of these vars.
//
// Misconfiguration is reported through the logger and costs the source its
// slot; it never costs the node its boot, and it never admits the source
// unverified. A receiver serving one of five sources is a visible, partial
// outage; a receiver serving five sources with one of them unsigned is a
// silent hole.
//
// A source named after a DECLARED connector is misconfiguration of that kind
// (memql#5707 residual): the connector reads a row under its own name as
// verified by its own secret, so the name is not the environment's to pin.
// It is dropped here, at boot, with the env vars named, rather than left to
// resolveSource's per-request refusal -- which answers the same 404 but says
// so only in a log line written when a delivery arrives, so a deploy
// configured that way booted clean and failed every delivery silently.
func LoadConfig(logger *slog.Logger) Config {
	reader := env.NewEnvReader("MEMQL_INBOUND")
	cfg := Config{
		Enabled:      true,
		MaxBodyBytes: defaultMaxBodyBytes,
		Tolerance:    defaultToleranceSeconds * time.Second,
		Sources:      map[string]SourceConfig{},
	}
	if b, err := reader.OptionalBool("ENABLED"); err == nil && b != nil {
		cfg.Enabled = *b
	}
	if ptr, err := reader.OptionalInt("MAX_BODY_BYTES"); err == nil && ptr != nil && *ptr > 0 {
		cfg.MaxBodyBytes = *ptr
	}
	if ptr, err := reader.OptionalInt("TIMESTAMP_TOLERANCE_SECONDS"); err == nil && ptr != nil && *ptr > 0 {
		cfg.Tolerance = time.Duration(*ptr) * time.Second
	}

	raw, _ := reader.String("SOURCE_ALLOWLIST")
	for _, name := range splitAllowlist(raw) {
		src, err := loadSource(name)
		if err != nil {
			if logger != nil {
				logger.Error("inbound receiver: source dropped, it will be refused with 404",
					"source", name, "error", err)
			}
			continue
		}
		if src.Scheme == SchemeNone && logger != nil {
			logger.Warn("inbound receiver: source accepts UNVERIFIED requests",
				"source", name,
				"why", "MEMQL_INBOUND_SOURCE_"+envSuffix(name)+"_SIGNATURE_SCHEME=none")
		}
		cfg.Sources[src.Name] = src
	}
	return cfg
}

// loadSource resolves one source's policy, failing closed on anything it
// cannot make sense of.
func loadSource(name string) (SourceConfig, error) {
	if !sourceNamePattern.MatchString(name) {
		return SourceConfig{}, fmt.Errorf("source name %q is not a valid path segment "+
			"(want %s)", name, sourceNamePattern)
	}
	prefix := "MEMQL_INBOUND_SOURCE_" + envSuffix(name) + "_"
	// DECLARED, not bound: shopify and its kin are declared from an init(),
	// so the answer is the same at every point of boot and on every node of
	// this build, while binding happens later in the integrations phase. The
	// dispatcher that reads the staged row may run on another replica, which
	// is why "not bound HERE yet" is no reason to admit the pin.
	if memqlsync.IsDeclared(name) {
		return SourceConfig{}, fmt.Errorf("%s* pins %q, which is the %q connector's own source name: "+
			"the connector reads a row staged under it as verified by its own secret, so an env secret "+
			"may not verify one -- remove %s* and %q from MEMQL_INBOUND_SOURCE_ALLOWLIST, or rename the "+
			"source", prefix, name, name, prefix, name)
	}
	src := SourceConfig{
		Name:             name,
		Secret:           os.Getenv(prefix + "SECRET"),
		Scheme:           strings.TrimSpace(os.Getenv(prefix + "SIGNATURE_SCHEME")),
		SignatureHeader:  strings.TrimSpace(os.Getenv(prefix + "SIGNATURE_HEADER")),
		SignaturePrefix:  strings.TrimSpace(os.Getenv(prefix + "SIGNATURE_PREFIX")),
		TimestampHeader:  strings.TrimSpace(os.Getenv(prefix + "TIMESTAMP_HEADER")),
		DedupeHeader:     strings.TrimSpace(os.Getenv(prefix + "DEDUPE_HEADER")),
		ForwardHeaders:   splitAllowlist(os.Getenv(prefix + "FORWARD_HEADERS")),
		ElementSeparator: strings.TrimSpace(os.Getenv(prefix + "ELEMENT_SEPARATOR")),
		SignatureElement: strings.TrimSpace(os.Getenv(prefix + "SIGNATURE_ELEMENT")),
		TimestampElement: strings.TrimSpace(os.Getenv(prefix + "TIMESTAMP_ELEMENT")),
		JWTIssuer:        strings.TrimSpace(os.Getenv(prefix + "JWT_ISSUER")),
	}
	// Before the scheme switch too, for the cap's reason below: an issuer on a
	// source whose scheme carries no token -- an unverified one included -- would
	// read as checked and check nothing, and an operator who wrote it meant
	// something by it.
	if src.JWTIssuer != "" && src.Scheme != SchemeJWTHS256BodySHA256 {
		return SourceConfig{}, fmt.Errorf("%sJWT_ISSUER is set but %sSIGNATURE_SCHEME=%q carries no token to name an issuer: "+
			"set the scheme to %q, or remove JWT_ISSUER", prefix, prefix, src.Scheme, SchemeJWTHS256BodySHA256)
	}
	// Before the scheme switch, which returns early for "none": an unverified
	// source is the one that most needs a cap of its own to be the one it gets.
	// A value that is not a positive whole number of bytes costs the source its
	// slot like every other setting here, rather than reading as "no cap of its
	// own" -- an operator who wrote one meant something by it.
	if raw := strings.TrimSpace(os.Getenv(prefix + "MAX_BODY_BYTES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return SourceConfig{}, fmt.Errorf("%sMAX_BODY_BYTES=%q is not a positive whole number of bytes", prefix, raw)
		}
		src.MaxBodyBytes = n
	}

	switch src.Scheme {
	case SchemeNone:
		return src, nil
	case SchemeHMACSHA256Hex, SchemeHMACSHA256Base64, SchemeJWTHS256BodySHA256, SchemeEd25519TimestampBody:
	case "":
		return SourceConfig{}, fmt.Errorf("%sSIGNATURE_SCHEME is unset -- set it to %q, %q, %q or, "+
			"to accept unverified, an explicit %q", prefix,
			SchemeHMACSHA256Hex, SchemeHMACSHA256Base64, SchemeJWTHS256BodySHA256, SchemeNone)
	default:
		return SourceConfig{}, fmt.Errorf("%sSIGNATURE_SCHEME=%q is not a known scheme (want %q, %q, %q or %q)",
			prefix, src.Scheme, SchemeHMACSHA256Hex, SchemeHMACSHA256Base64, SchemeJWTHS256BodySHA256, SchemeNone)
	}
	if src.Secret == "" {
		return SourceConfig{}, fmt.Errorf("%sSECRET is empty, so the signature could not be checked", prefix)
	}
	if src.SignatureHeader == "" {
		return SourceConfig{}, fmt.Errorf("%sSIGNATURE_HEADER is unset, so there is nothing to check", prefix)
	}
	if src.Scheme == SchemeEd25519TimestampBody {
		if src.TimestampHeader == "" {
			return SourceConfig{}, fmt.Errorf("%sTIMESTAMP_HEADER is required for %q", prefix, src.Scheme)
		}
		if src.ElementSeparator != "" || src.SignatureElement != "" || src.TimestampElement != "" || src.JWTIssuer != "" {
			return SourceConfig{}, fmt.Errorf("%sEd25519 uses a raw signature and timestamp, not composite or JWT fields", prefix)
		}
		return src, nil
	}
	if src.Scheme == SchemeJWTHS256BodySHA256 {
		if err := checkJWTSource(src, prefix); err != nil {
			return SourceConfig{}, err
		}
		return src, nil
	}

	// The composite-header trio is all-or-nothing, and each half is refused
	// separately because each half fails DIFFERENTLY and neither failure names
	// itself. A separator without an element key leaves nothing to select, so
	// every delivery 401s on a digest that is really a whole header. An element
	// key without a separator is silently ignored, so the source verifies
	// against the raw header and 401s too -- the same flat status code, from a
	// configuration that looks more complete than the one that would work.
	if src.SignatureElement != "" && src.ElementSeparator == "" {
		return SourceConfig{}, fmt.Errorf("%sSIGNATURE_ELEMENT is set but %sELEMENT_SEPARATOR is not, "+
			"so the header would be checked whole and every delivery would be refused", prefix, prefix)
	}
	if src.TimestampElement != "" && src.ElementSeparator == "" {
		return SourceConfig{}, fmt.Errorf("%sTIMESTAMP_ELEMENT is set but %sELEMENT_SEPARATOR is not, "+
			"so no timestamp would be read and the replay window would be off", prefix, prefix)
	}
	if src.ElementSeparator != "" {
		if src.SignatureElement == "" {
			return SourceConfig{}, fmt.Errorf("%sELEMENT_SEPARATOR is set but %sSIGNATURE_ELEMENT is not, "+
				"so there is no way to say which element carries the digest", prefix, prefix)
		}
		// A composite header carries its timestamp inside itself, so pointing
		// TimestampHeader at a DIFFERENT header is a configuration that cannot
		// be satisfied -- the value it would read was never signed.
		if src.TimestampElement != "" && src.TimestampHeader != "" && src.TimestampHeader != src.SignatureHeader {
			return SourceConfig{}, fmt.Errorf("%sTIMESTAMP_HEADER=%q differs from %sSIGNATURE_HEADER=%q "+
				"while a TIMESTAMP_ELEMENT is set: a composite header carries its timestamp inside itself, "+
				"so the other header's value was never signed", prefix, src.TimestampHeader, prefix, src.SignatureHeader)
		}
	}
	return src, nil
}

// checkJWTSource holds a jwt-hs256-body-sha256 source to what that scheme can honour.
//
// THE ISSUER IS REQUIRED: without one, a token signed under the secret would verify
// whichever key it named. A TIMESTAMP HEADER AND A COMPOSITE HEADER ARE REFUSED, each
// for its own reason. The token carries its own times, so a timestamp header beside it
// was never signed, and folded into the row's identity (identityKeyFor) an unsigned value
// would let one captured delivery mint a row per value. And the token is the header's
// whole value, so there are no elements to select. Each is refused rather than ignored,
// because an operator who wrote one meant something by it.
func checkJWTSource(src SourceConfig, prefix string) error {
	if src.JWTIssuer == "" {
		return fmt.Errorf("%sJWT_ISSUER is unset, so a token signed under the secret would verify whichever key it named: "+
			"set it to the key the sender signs as", prefix)
	}
	if src.TimestampHeader != "" {
		return fmt.Errorf("%sTIMESTAMP_HEADER is set, but a %q token carries its own times, so that header's value "+
			"was never signed: remove it", prefix, SchemeJWTHS256BodySHA256)
	}
	if src.ElementSeparator != "" || src.SignatureElement != "" || src.TimestampElement != "" {
		return fmt.Errorf("%sELEMENT_SEPARATOR, SIGNATURE_ELEMENT and TIMESTAMP_ELEMENT describe a header of k=v elements, "+
			"and a %q header is one token: remove them", prefix, SchemeJWTHS256BodySHA256)
	}
	return nil
}

// envSuffix maps a source name onto the env-var spelling of it.
func envSuffix(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// splitAllowlist parses the comma-separated allowlist. Entries are trimmed and
// lowercased (the URL segment is matched case-sensitively against the
// lowercased name); empties are dropped.
func splitAllowlist(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}
