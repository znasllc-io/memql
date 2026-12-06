package calls

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
)

// HistoryRequest is bounded by the service before any graph read. Dates and
// cursor are wire strings so validation has one implementation for every caller.
type HistoryRequest struct {
	Archive                                bool
	Limit, Period                          int
	Cursor, Search, Role, Status, From, To string
}

type HistoryCall struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Role            string `json:"role"`
	Status          string `json:"status"`
	StartedAt       string `json:"startedAt,omitempty"`
	ScheduledAt     string `json:"scheduledAt,omitempty"`
	EndedAt         string `json:"endedAt,omitempty"`
	DurationSeconds *int64 `json:"durationSeconds"`
	CostCents       *int64 `json:"costCents"`
	CanRename       bool   `json:"canRename"`
	CanArchive      bool   `json:"canArchive"`
	ArchivedAt      string `json:"archivedAt,omitempty"`
	DeleteAt        string `json:"deleteAt,omitempty"`
	StillsServed    *int64 `json:"stillsServed,omitempty"`
	// Transcript is present only on the entry of a transcribed call (design
	// 2026-11-29-transcripts section 7): what this Callkey can do with its transcript now.
	Transcript *HistoryTranscriptSummary `json:"transcript,omitempty"`
}

// HistoryTranscriptSummary is a transcribed call's transcript as one Callkey's history
// entry shows it. Status is "pending" until the transcript closes, AvailableAt (RFC 3339)
// then saying about when it will, once the call has ended; "available" once it closed and
// this Callkey may read it; "unavailable" when it may not, or no longer can: it never
// became a reader, the host removed it, the entry is archived, or the transcript was
// deleted.
type HistoryTranscriptSummary struct {
	Status      string `json:"status"`
	AvailableAt string `json:"availableAt,omitempty"`
}

// HistoryTranscript is the answer of the history transcript actions (transcript_status,
// transcript_read, transcript_email, transcript_remove) and of the agent's transcript
// action. Status and AvailableAt are the summary's. DeleteAt is when the transcript is
// deleted, once it closed. RemovedParticipants counts the participants who removed their
// words, never naming them; WordsRemoved says this Callkey did. Email is this Callkey's own
// emailed copy, to nobody else (its address is gone once the send finished). Gaps and Lines
// come only once the transcript is available; Lines are one page of at most
// TranscriptReadPage lines, and Cursor, when present, asks for the next.
type HistoryTranscript struct {
	Status              string                  `json:"status"`
	AvailableAt         string                  `json:"availableAt,omitempty"`
	DeleteAt            string                  `json:"deleteAt,omitempty"`
	Title               string                  `json:"title,omitempty"`
	StartedAt           string                  `json:"startedAt,omitempty"`
	EndedAt             string                  `json:"endedAt,omitempty"`
	RemovedParticipants int                     `json:"removedParticipants"`
	WordsRemoved        bool                    `json:"wordsRemoved"`
	Email               *HistoryTranscriptEmail `json:"email,omitempty"`
	Gaps                []TranscriptGap         `json:"gaps,omitempty"`
	Lines               []TranscriptLine        `json:"lines,omitempty"`
	Cursor              string                  `json:"cursor,omitempty"`
}

// HistoryTranscriptEmail is the requesting Callkey's emailed copy: the address it gave
// (empty once the send finished, when the address is deleted) and the delivery's status,
// one of pending, sent, captured, not_sent, uncertain or cancelled.
type HistoryTranscriptEmail struct {
	Address string `json:"address"`
	Status  string `json:"status"`
}

type HistorySeries struct {
	Date            string `json:"date"`
	Calls           *int64 `json:"calls"`
	DurationSeconds *int64 `json:"durationSeconds"`
	CostCents       *int64 `json:"costCents"`
}

type HistoryOverview struct {
	HostedCalls    *int64                  `json:"hostedCalls"`
	JoinedCalls    *int64                  `json:"joinedCalls"`
	Currency       string                  `json:"currency"`
	PeriodDays     int                     `json:"periodDays"`
	AvailableCents *int64                  `json:"availableCents"`
	ReservedCents  *int64                  `json:"reservedCents"`
	SpendCents     *int64                  `json:"spendCents"`
	HostedSeconds  *int64                  `json:"hostedSeconds"`
	Series         []HistorySeries         `json:"series"`
	Ledger         *HistoryLedger          `json:"ledger,omitempty"`
	Usage          *HistoryConfiguredUsage `json:"usage,omitempty"`
}

// HistoryLedger counts posted wallet entries in the selected UTC period. It is
// not provider cash revenue, net refunds, reserved funds, or an expense estimate.
type HistoryLedger struct {
	Basis             string `json:"basis"`
	Status            string `json:"status"`
	CreditedCents     *int64 `json:"creditedCents"`
	UsageDebitedCents *int64 `json:"usageDebitedCents"`
	PassDebitedCents  *int64 `json:"passDebitedCents"`
	FinancialReview   *bool  `json:"financialReview"`
}

// HistoryConfiguredUsage describes retained hosted calls, including archives
// before their deletion deadline. Configuration is not evidence of AI runtime.
type HistoryConfiguredUsage struct {
	Basis            string `json:"basis"`
	Status           string `json:"status"`
	InsightsCalls    *int64 `json:"insightsCalls"`
	ResourcesCalls   *int64 `json:"resourcesCalls"`
	AgentHostedCalls *int64 `json:"agentHostedCalls"`
}

type HistoryPage struct {
	AccountID   string          `json:"accountId"`
	Calls       []HistoryCall   `json:"calls"`
	NextCursor  string          `json:"nextCursor,omitempty"`
	Collecting  bool            `json:"collecting"`
	Overview    HistoryOverview `json:"overview"`
	CurrentCall *HistoryCall    `json:"currentCall,omitempty"`
}

// HistoryActionRequest is one action on a history entry. Email is the address a
// transcript_email asks the transcript to be sent to; Cursor is a transcript_read page's
// cursor, as the previous page answered it. Every other action refuses both.
type HistoryActionRequest struct {
	Action            string  `json:"action"`
	ID                string  `json:"id"`
	Title             *string `json:"title,omitempty"`
	ConfirmationToken string  `json:"confirmationToken,omitempty"`
	Acknowledged      bool    `json:"acknowledged,omitempty"`
	Email             string  `json:"email,omitempty"`
	Cursor            string  `json:"cursor,omitempty"`
}

// HistoryActionResult answers a history action. Every transcript action answers
// Transcript, never an empty body.
type HistoryActionResult struct {
	DeleteAt          string             `json:"deleteAt,omitempty"`
	ConfirmationToken string             `json:"confirmationToken,omitempty"`
	Call              *HistoryCall       `json:"call,omitempty"`
	Transcript        *HistoryTranscript `json:"transcript,omitempty"`
}

// HistoryDigest is a length-framed keyed identifier, not authorization. Its
// domain separates history entries, archive confirmations and pagination from
// invitation capabilities. A purged entry's opaque id retains no source ids.
func HistoryDigest(pepper []byte, purpose string, parts ...string) string {
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte("memql.calls.history.v1\x00" + purpose + "\x00"))
	for _, part := range parts {
		mac.Write(binary.BigEndian.AppendUint32(nil, uint32(len(part))))
		mac.Write([]byte(part))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// SealHistoryToken authenticates an opaque bounded payload; callers still must
// validate its scope, expiry and expected row version against fresh state.
func SealHistoryToken(pepper []byte, purpose string, payload []byte) string {
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + HistoryDigest(pepper, purpose, encoded)
}

func OpenHistoryToken(pepper []byte, purpose, token string) ([]byte, bool) {
	if len(token) > 4096 {
		return nil, false
	}
	var split int
	for split = len(token) - 1; split >= 0 && token[split] != '.'; split-- {
	}
	if split <= 0 {
		return nil, false
	}
	body, signature := token[:split], token[split+1:]
	if !hmac.Equal([]byte(signature), []byte(HistoryDigest(pepper, purpose, body))) {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(body)
	return decoded, err == nil
}
