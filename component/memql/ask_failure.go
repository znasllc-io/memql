package memql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/uuid"
)

const askFailureMessage = "This work could not be completed."

// AskFailure is the public failure of a turn. The cause remains available to
// operators and Go callers and is never serialized as part of a conversation.
type AskFailure struct {
	ErrorID string
	message string
	cause   error
}

func (f *AskFailure) Error() string { return f.message }
func (f *AskFailure) Unwrap() error { return f.cause }

// The last three random bytes of a persisted run UUID are also a searchable
// suffix of the work record. This gives historical runs the same reference on
// every replica without a migration. Turn-only failures use their receipt key.
func askFailureReference(key string) string {
	if uid, err := uuid.Parse(BareShortId(key)); err == nil {
		return fmt.Sprintf("ERR-%x", uid[13:])
	}
	digest := sha256.Sum256([]byte(key))
	return fmt.Sprintf("ERR-%x", digest[:3])
}

func askPublicFailure(key, status string, cause error) *AskFailure {
	var known *AskFailure
	if errors.As(cause, &known) {
		return known
	}
	message := askFailureMessage
	if status == "cancelled" {
		message = "This work was cancelled."
	}
	return &AskFailure{ErrorID: askFailureReference(key), message: message, cause: cause}
}

// Snapshot reads can outlive the originating stream. Keep repeated reads of
// a historical failure from filling operator logs. A collision only causes
// an extra log later; it never hides a different diagnostic.
type askFailureLogCache struct {
	mu     sync.Mutex
	recent [256][sha256.Size]byte
}

func (e *MemQLEngine) logAskFailure(ctx context.Context, failure *AskFailure, conversationID, turnID, runID string) {
	sum := sha256.Sum256([]byte(failure.ErrorID + "/" + runID + "/" + turnID + "/" + failure.cause.Error()))
	cache := &e.askFailureLogs
	cache.mu.Lock()
	if cache.recent[sum[0]] == sum {
		cache.mu.Unlock()
		return
	}
	cache.recent[sum[0]] = sum
	cache.mu.Unlock()
	log := slog.Default()
	if e.Component != nil && e.Logger != nil {
		log = e.Logger
	}
	log.ErrorContext(ctx, "Work conversation failed", "errorId", failure.ErrorID, "conversationId", conversationID, "turnId", turnID, "runId", runID, "error", failure.cause)
}

// The complete observation stays in the work journal. A failed observation can
// also have raw provider/tool output in its arguments, text, or nested call.
func askPublicActivity(event WorkEvent, key string) WorkEvent {
	if event.Kind == "run" && event.Phase == "waiting" && event.Error != "" {
		event.Error = "Work is waiting for input."
		return event
	}
	if event.Error == "" && (event.Call == nil || event.Call.Error == "") && event.Phase != "failed" && event.Phase != "cancelled" {
		return event
	}
	failure := askPublicFailure(key, event.Phase, nil)
	if accessReferencePattern.MatchString(event.ErrorID) {
		failure.ErrorID = event.ErrorID
	}
	public := WorkEvent{ID: event.ID, Kind: event.Kind, Phase: event.Phase, At: event.At, Error: failure.Error(), ErrorID: failure.ErrorID}
	if event.Kind == "action" && event.Phase == "fallback" && event.Name == "Routing message" {
		public.Name = "Routing message"
		public.Error = "Routing was skipped. The message continued as a new request."
	}
	return public
}

func (turn *AskTurn) failureKey(conversationID string) string {
	if turn.RunID != "" {
		return turn.RunID
	}
	return BareShortId(conversationID) + "/" + turn.ID
}
