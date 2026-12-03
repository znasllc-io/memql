package calls

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const CameraWatchDeclarationVersion = "callkey-camera-watch-declaration-v1"

var CameraWatchPaces = []int{5, 10, 15, 30, 60, 120, 300}

func ValidCameraWatchPace(seconds int) bool { return slices.Contains(CameraWatchPaces, seconds) }

// CameraWatchShape is deliberately additive: a grant with none of these fields
// retains its existing digest and receives neither frames nor notify authority.
func CameraWatchShape(r DelegationRequest) bool {
	frames := slices.Contains(r.Scopes, "frames")
	notify := slices.Contains(r.Scopes, "notify")
	if !frames && (r.FramePaceSeconds != 0 || r.FrameRecipient != "" || r.FrameDeclaration != "" || r.StillsOnly) {
		return false
	}
	if !notify && r.NotifyAlerts {
		return false
	}
	if !frames {
		return true
	}
	recipient := strings.TrimSpace(r.FrameRecipient)
	return len(r.ResourceIDs) > 0 && ValidCameraWatchPace(r.FramePaceSeconds) && r.FrameDeclaration == CameraWatchDeclarationVersion &&
		r.Participation == "adults_only" && recipient == r.FrameRecipient && recipient != "" && utf8.RuneCountInString(recipient) <= 200 && strings.IndexFunc(recipient, unicode.IsControl) < 0
}

type CameraViewRequest struct {
	Action          string `json:"action"`
	RoomID          string `json:"roomId"`
	IntervalSeconds int    `json:"intervalSeconds,omitempty"`
	Note            string `json:"note,omitempty"`
}

func ValidCameraViewRequest(r CameraViewRequest) bool {
	if r.RoomID == "" || len(r.RoomID) > 128 || r.Action != "open" && r.Action != "close" {
		return false
	}
	if r.Action == "close" {
		return r.IntervalSeconds == 0 && r.Note == ""
	}
	return ValidCameraWatchPace(r.IntervalSeconds) && utf8.RuneCountInString(r.Note) <= 1000 && strings.IndexFunc(r.Note, unicode.IsControl) < 0
}

// CameraViewing is safe for every seat in the call. Grant ids, private account
// limits and publisher credentials are deliberately absent.
type CameraViewing struct {
	ID              string    `json:"id"`
	RoomID          string    `json:"roomId"`
	AgentSeatID     string    `json:"agentSeatId"`
	AgentName       string    `json:"agentName"`
	Recipient       string    `json:"recipient"`
	IntervalSeconds int       `json:"intervalSeconds"`
	Note            string    `json:"note,omitempty"`
	State           string    `json:"state"`
	OpenedAt        time.Time `json:"openedAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
	ClosedAt        time.Time `json:"closedAt,omitempty"`
	Held            bool      `json:"held"`
	StillsOnly      bool      `json:"stillsOnly"`
	CameraID        string    `json:"cameraId,omitempty"`
	CameraName      string    `json:"cameraName,omitempty"`
	CameraIdentity  string    `json:"cameraIdentity,omitempty"`
}

type CameraFrameRequest struct {
	RoomID string `json:"roomId"`
	Full   bool   `json:"full,omitempty"`
}

func ValidCameraFrameRequest(r CameraFrameRequest) bool {
	return r.RoomID != "" && len(r.RoomID) <= 128
}

type CameraFrameResult struct {
	Image           string    `json:"image,omitempty"`
	CapturedAt      time.Time `json:"capturedAt,omitempty"`
	ResourceID      string    `json:"resourceId,omitempty"`
	Sequence        int64     `json:"sequence,omitempty"`
	NextStillAt     time.Time `json:"nextStillAt,omitempty"`
	SourceLiveUntil time.Time `json:"sourceLiveUntil,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	RetryAfterMs    int64     `json:"retryAfterMs,omitempty"`
}

type CameraNotifyRequest struct {
	RoomID         string `json:"roomId"`
	Kind           string `json:"kind"`
	Text           string `json:"text"`
	IdempotencyKey string `json:"idempotencyKey"`
}

var cameraNotifyOperation = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

var cameraNotifyWebAddress = regexp.MustCompile(`(?i)(?:\b[a-z][a-z0-9+.-]*://|\bwww\.|(?:^|[\s<])[\w.-]+\.[a-z]{2,}(?:[/:>]|$|\s))`)

func ValidCameraNotifyRequest(r CameraNotifyRequest) bool {
	limit := 4000
	if r.Kind == "alert" {
		limit = 500
	}
	return r.RoomID != "" && len(r.RoomID) <= 128 && (r.Kind == "alert" || r.Kind == "report") &&
		r.Text != "" && utf8.RuneCountInString(r.Text) <= limit && strings.TrimSpace(r.Text) == r.Text && !cameraNotifyWebAddress.MatchString(r.Text) &&
		strings.IndexFunc(r.Text, func(char rune) bool { return char == '\r' || unicode.IsControl(char) && char != '\n' && char != '\t' }) < 0 &&
		cameraNotifyOperation.MatchString(r.IdempotencyKey)
}

type CameraReportAddress struct {
	Masked  string `json:"masked"`
	Status  string `json:"status"`
	Pending bool   `json:"pending"`
}

type CameraNotifyResult struct {
	Status  string `json:"status"`
	Address string `json:"address"`
	Reason  string `json:"reason,omitempty"`
}
