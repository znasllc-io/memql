// Package goalproof stores the short-lived authorization a registered passkey
// creates for one exact goal-plan decision. Only the random handle leaves Identity.
package goalproof

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/work"
)

var ErrInvalid = errors.New("the goal-plan authorization is invalid, expired, or already used")

// Intent is persisted in the one-use WebAuthn challenge before user verification.
type Intent struct {
	Owner        string
	ApprovalID   string
	ArtifactHash string
	Acknowledged bool
}

func NewIntent(owner, approvalID, artifactHash string, acknowledged bool) (Intent, error) {
	owner = strings.TrimPrefix(owner, "v1:identity:user:")
	approvalID = strings.TrimPrefix(approvalID, "v1:work:approval:")
	if !validID(owner) || !validID(approvalID) || len(artifactHash) != sha256.Size*2 || artifactHash != strings.ToLower(artifactHash) {
		return Intent{}, ErrInvalid
	}
	if _, err := hex.DecodeString(artifactHash); err != nil {
		return Intent{}, ErrInvalid
	}
	return Intent{owner, approvalID, artifactHash, acknowledged}, nil
}

func validID(id string) bool {
	return id != "" && len(id) <= 512 && !strings.ContainsAny(id, ":\x00\r\n\t ") && id == strings.TrimSpace(id)
}

func handleDigest(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return hex.EncodeToString(sum[:])
}

var ErrAcknowledgement = errors.New("review and acknowledge how goal execution works before approving your first plan")

type CurrentReview struct {
	Plan                 json.RawMessage
	NeedsAcknowledgement bool
}

// Review returns the frozen executor artifact and the current owner acknowledgement state.
func Review(ctx context.Context, db *sql.DB, intent Intent, requireAcknowledgement bool) (*CurrentReview, error) {
	if db == nil {
		return nil, errors.New("goal-plan proof storage unavailable")
	}
	var subject []byte
	var previouslyAcknowledged bool
	err := db.QueryRowContext(ctx, `SELECT subject, EXISTS (SELECT 1 FROM memql_goal_plan_acks WHERE owner_user_id=$1)
    FROM memql_goal_plan_reviews WHERE owner_user_id=$1 AND approval_id=$2 AND artifact_hash=$3 AND decision=''`, intent.Owner, intent.ApprovalID, intent.ArtifactHash).Scan(&subject, &previouslyAcknowledged)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	var review map[string]any
	if err := json.Unmarshal(subject, &review); err != nil {
		return nil, err
	}
	firstUse, ok := review["firstUseAcknowledgementRequired"].(bool)
	if !ok || review["reviewType"] != work.GoalExecutionReview || review["ownerUserId"] != intent.Owner || work.ArtifactHash(review) != intent.ArtifactHash {
		return nil, ErrInvalid
	}
	needsAcknowledgement := firstUse && !previouslyAcknowledged
	if requireAcknowledgement && needsAcknowledgement && !intent.Acknowledged {
		return nil, ErrAcknowledgement
	}
	return &CurrentReview{Plan: subject, NeedsAcknowledgement: needsAcknowledgement}, nil
}

func Issue(ctx context.Context, db *sql.DB, intent Intent) (string, error) {
	if db == nil {
		return "", errors.New("goal-plan proof storage unavailable")
	}
	bound, err := NewIntent(intent.Owner, intent.ApprovalID, intent.ArtifactHash, intent.Acknowledged)
	if err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	handle := base64.RawURLEncoding.EncodeToString(raw[:])
	_, err = db.ExecContext(ctx, `WITH expired AS (
		SELECT proof_hash FROM memql_goal_passkey_proofs WHERE expires_at <= clock_timestamp()
		ORDER BY expires_at LIMIT 128 FOR UPDATE SKIP LOCKED
	), removed AS (
		DELETE FROM memql_goal_passkey_proofs WHERE proof_hash IN (SELECT proof_hash FROM expired)
	)
	INSERT INTO memql_goal_passkey_proofs (proof_hash, owner_user_id, approval_id, artifact_hash, acknowledged, expires_at)
	VALUES ($1,$2,$3,$4,$5,clock_timestamp() + interval '5 minutes')`,
		handleDigest(handle), bound.Owner, bound.ApprovalID, bound.ArtifactHash, bound.Acknowledged)
	if err != nil {
		return "", err
	}
	return handle, nil
}

// Consume runs inside the same transaction that grants execution and records
// the first-use acknowledgement. Rolling the transaction back restores the proof.
func Consume(ctx context.Context, tx *sql.Tx, handle, owner, approvalID, artifactHash string, acknowledged bool) error {
	intent, err := NewIntent(owner, approvalID, artifactHash, acknowledged)
	if err != nil || tx == nil || len(handle) != base64.RawURLEncoding.EncodedLen(32) {
		return ErrInvalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(handle)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != handle {
		return ErrInvalid
	}
	var consumed bool
	err = tx.QueryRowContext(ctx, `DELETE FROM memql_goal_passkey_proofs
		WHERE proof_hash=$1 AND owner_user_id=$2 AND approval_id=$3 AND artifact_hash=$4
		AND acknowledged=$5 AND expires_at > clock_timestamp() RETURNING true`,
		handleDigest(handle), intent.Owner, intent.ApprovalID, intent.ArtifactHash, intent.Acknowledged).Scan(&consumed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalid
	}
	return err
}
