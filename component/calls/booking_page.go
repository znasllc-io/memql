package calls

import (
	"slices"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"
)

// BookingPageSettings is an account owner's offer. A type's format describes the
// meeting, while a published Skill version independently selects its guidance.
type BookingPageSettings struct {
	ImportedCalendar *ImportedBusyCalendar `json:"importedCalendar,omitempty"`
	BookingAvailabilityRules
	PageID    string         `json:"pageId,omitempty"`
	Revision  int64          `json:"revision"`
	Published bool           `json:"published"`
	Title     string         `json:"title"`
	TimeZone  string         `json:"timeZone"`
	Hours     []BookingHours `json:"hours"`
	Types     []BookingType  `json:"types"`
}

type BookingHours struct {
	Weekday int    `json:"weekday"` // Sunday is zero, in the host's named zone.
	Start   string `json:"start"`
	End     string `json:"end"`
}

type BookingType struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	Format           string `json:"format"`
	ParticipantLimit int    `json:"participantLimit,omitempty"`
	Durations        []int  `json:"durations"`
	SkillID          string `json:"skillId,omitempty"`
	SkillVersion     int    `json:"skillVersion,omitempty"`
	SkillTitle       string `json:"skillTitle,omitempty"`
	// Transcription turns Insights on for every booking of this type and
	// transcribes the call (design 2026-11-29-transcripts section 1).
	Transcription bool `json:"transcription,omitempty"`
}

// Seats includes the facilitator. Existing meeting types were two-person rooms.
func (t BookingType) Seats() int {
	if t.ParticipantLimit == 0 {
		return 2
	}
	return t.ParticipantLimit
}

type BookingPublicPage struct {
	EmailConfirmation bool          `json:"emailConfirmation,omitempty"`
	PageID            string        `json:"pageId"`
	Title             string        `json:"title"`
	TimeZone          string        `json:"timeZone"`
	Types             []BookingType `json:"types"`
}

type BookingPageRequest struct {
	End               string               `json:"end,omitempty"`
	InviteeName       string               `json:"inviteeName,omitempty"`
	ConfirmationEmail string               `json:"confirmationEmail,omitempty"`
	Action            string               `json:"action"`
	AccountID         string               `json:"accountId,omitempty"`
	PageID            string               `json:"pageId,omitempty"`
	Settings          *BookingPageSettings `json:"settings,omitempty"`
	TypeID            string               `json:"typeId,omitempty"`
	DurationMinutes   int                  `json:"durationMinutes,omitempty"`
	Start             string               `json:"start,omitempty"`
	ManageToken       string               `json:"manageToken,omitempty"`
	RequestID         string               `json:"requestId,omitempty"`
	TimeZone          string               `json:"timeZone,omitempty"`
}

// BookingCalendarStatus is a private projection for the authenticated key holder.
type BookingCalendarStatus struct {
	Status      string `json:"status"`
	SettingsURL string `json:"settingsUrl,omitempty"`
}

type CalendarCall struct {
	ID     string     `json:"id"`
	Title  string     `json:"title"`
	Start  time.Time  `json:"start"`
	End    *time.Time `json:"end"`
	Status string     `json:"status"`
	Role   string     `json:"role"`
	Kind   string     `json:"kind"`
}

type CallkeyCalendarWindow struct {
	AccountID string         `json:"accountId"`
	Events    []CalendarCall `json:"events"`
}

type BookingPageResult struct {
	CalendarWindow *CallkeyCalendarWindow `json:"calendarWindow,omitempty"`
	Calendar       *BookingCalendarStatus `json:"calendar,omitempty"`
	Settings       *BookingPageSettings   `json:"settings,omitempty"`
	Page           *BookingPublicPage     `json:"page,omitempty"`
	Slots          []string               `json:"slots,omitempty"`
	Booking        *PublicBooking         `json:"booking,omitempty"`
	Upcoming       []HostedBooking        `json:"upcoming,omitempty"`
}

type PublicBooking struct {
	ICS                string `json:"ics,omitempty"`
	ConfirmationStatus string `json:"confirmationStatus,omitempty"`
	ID                 string `json:"id"`
	PageID             string `json:"pageId"`
	TypeID             string `json:"typeId"`
	Title              string `json:"title"`
	Start              string `json:"start"`
	End                string `json:"end"`
	Status             string `json:"status"`
	DurationMinutes    int    `json:"durationMinutes"`
	TimeZone           string `json:"timeZone"`
	GuestURL           string `json:"guestUrl,omitempty"`
	ManageToken        string `json:"manageToken,omitempty"`
}

type HostedBooking struct {
	ManageToken string `json:"manageToken,omitempty"`
	InviteeName string `json:"inviteeName,omitempty"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Start       string `json:"start"`
	End         string `json:"end"`
	HostURL     string `json:"hostUrl"`
}

// A public page offers at most a rolling month, subject to the site's own
// scheduling horizon. This also bounds computation and response size.
const BookingPageHorizon = 30 * 24 * time.Hour

func BookingTimeZone(name string) (*time.Location, error) {
	// Local depends on the machine serving this request. Empty maps to UTC in Go.
	if name != "" && name != "Local" && len(name) <= 100 {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc, nil
		}
	}
	return nil, Refuse(ErrInvalid, "booking_time_zone", "Choose a named time zone.")
}

func validBookingLabel(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= limit && strings.IndexFunc(s, unicode.IsControl) < 0
}

func ValidateBookingPage(s BookingPageSettings) error {
	if !validBookingLabel(s.Title, MaxScheduledTitleRunes) || s.Revision < 0 {
		return Refuse(ErrInvalid, "booking_page_settings", "Check the page title and revision.")
	}
	if _, err := BookingTimeZone(s.TimeZone); err != nil {
		return err
	}
	if err := s.ImportedCalendar.validate(); err != nil {
		return err
	}
	if _, err := bookingOverrides(s.BookingAvailabilityRules); err != nil {
		return err
	}
	if _, err := bookingWeek(s.Hours, len(s.DateOverrides) > 0); err != nil {
		return err
	}
	if len(s.Types) == 0 || len(s.Types) > 12 {
		return Refuse(ErrInvalid, "booking_types", "Choose between one and twelve meeting types.")
	}
	ids := make(map[string]bool, len(s.Types))
	for _, t := range s.Types {
		if !ValidWorkflowID(t.ID) || ids[t.ID] || !validBookingLabel(t.Title, MaxScheduledTitleRunes) {
			return Refuse(ErrInvalid, "booking_type", "Give each meeting type a title and a unique identifier.")
		}
		ids[t.ID] = true
		switch t.Format {
		case "one-on-one", "working-session", "presentation":
		default:
			return Refuse(ErrInvalid, "booking_format", "Choose a supported meeting format.")
		}
		if t.Seats() < 2 || t.Seats() > 100 || (t.Format == "one-on-one" && t.Seats() != 2) {
			return Refuse(ErrInvalid, "booking_capacity", "Choose a valid participant limit for this meeting format.")
		}
		if t.SkillID == "" {
			if t.SkillVersion != 0 || t.SkillTitle != "" {
				return Refuse(ErrInvalid, "booking_skill", "Select a published Skill version for guided meetings.")
			}
		} else if !ValidWorkflowID(t.SkillID) || t.SkillVersion < 1 || (t.SkillTitle != "" && !validBookingLabel(t.SkillTitle, 160)) {
			return Refuse(ErrInvalid, "booking_skill", "Select a published Skill version for guided meetings.")
		}
		if len(t.Durations) == 0 || len(t.Durations) > 8 {
			return Refuse(ErrInvalid, "booking_durations", "Choose between one and eight lengths per meeting type.")
		}
		for i, minutes := range t.Durations {
			c := CallConfiguration{DurationMinutes: minutes, ParticipantLimit: t.Seats(), RateVersion: PreviewRateVersion}
			if !ValidCallConfiguration(c) || slices.Contains(t.Durations[:i], minutes) {
				return Refuse(ErrInvalid, "booking_durations", "Select distinct, supported call lengths.")
			}
		}
	}
	return nil
}

// A weekly minute records its containing window and whether a call may start
// there. Using real instants to consult this table handles skipped and repeated
// wall times without choosing one ambiguous offset for a window boundary.
type bookingMinute struct {
	window int8
	start  bool
}

type bookingWeeklyHours [7]bookingDay

func clockMinute(s string, end bool) (int, bool) {
	if end && s == "24:00" {
		return 1440, true
	}
	v, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return 0, false
	}
	return v.Hour()*60 + v.Minute(), true
}

func bookingWeek(hours []BookingHours, allowEmpty bool) (*bookingWeeklyHours, error) {
	if len(hours) == 0 && !allowEmpty || len(hours) > 28 {
		return nil, Refuse(ErrInvalid, "booking_hours", "Choose between one and twenty-eight weekly availability windows.")
	}
	var week bookingWeeklyHours
	for i, h := range hours {
		if h.Weekday < 0 || h.Weekday > 6 || !week[h.Weekday].addWindow(h.Start, h.End, int8(i+1)) {
			return nil, Refuse(ErrInvalid, "booking_hours", "Choose non-overlapping hours with an end after the start.")
		}
	}
	return &week, nil
}

// BookingPageSlots returns UTC starts in ascending order. The caller supplies
// the key's native busy intervals, omitting the one being moved when authorized.
// A whole call must fit in one host window and satisfy the native schedule rules.
func BookingPageSlots(now time.Time, settings BookingPageSettings, typeID string, minutes int, policy Policy, busy []Interval, protected ...Interval) ([]time.Time, error) {
	offered := slices.ContainsFunc(settings.Types, func(t BookingType) bool {
		return t.ID == typeID && slices.Contains(t.Durations, minutes)
	})
	if !offered || minutes < 1 || minutes > 1440 {
		return nil, Refuse(ErrInvalid, "booking_duration", "Choose a length offered by this meeting type.")
	}
	loc, err := BookingTimeZone(settings.TimeZone)
	if err != nil {
		return nil, err
	}
	if err := settings.ImportedCalendar.validate(); err != nil {
		return nil, err
	}
	overrides, err := bookingOverrides(settings.BookingAvailabilityRules)
	if err != nil {
		return nil, err
	}
	week, err := bookingWeek(settings.Hours, len(overrides) > 0)
	if err != nil {
		return nil, err
	}
	slots := []time.Time{}
	if minutes > policy.MaxScheduledMinutes || len(busy) >= policy.MaxUpcomingScheduled {
		return slots, nil
	}
	length := time.Duration(minutes) * time.Minute
	last := now.UTC().Add(min(BookingPageHorizon, policy.ScheduleHorizon)).Truncate(time.Minute)
	// Walk backwards to count the continuous elapsed minutes remaining in each
	// window. A fall-back transition can leave and re-enter the same window;
	// checking only the local start and end would admit a call across a closure.
	var nextWindow int8
	var nextDate bookingDate
	earliest := now.Add(time.Duration(max(settings.MinimumNoticeMinutes, settings.BufferBeforeMinutes)) * time.Minute)
	// Check native limits against actual bookings only. Reserved breaks and the
	// proposed meeting’s own margins affect conflicts, never duration or quotas.
	blocks := append(append([]Interval(nil), busy...), protected...)
	remaining := 0
	for at := last.Add(length - time.Minute); !at.Before(earliest); at = at.Add(-time.Minute) {
		wall := at.In(loc)
		date := dateOf(wall)
		day := overrides[date]
		if day == nil {
			day = &week[wall.Weekday()]
		}
		m := day[wall.Hour()*60+wall.Minute()]
		if date != nextDate || m.window != nextWindow {
			nextDate = date
			remaining = 0
			nextWindow = m.window
		}
		remaining++
		if m.start && remaining >= minutes && !at.After(last) {
			span := settings.BufferedInterval(Interval{at, at.Add(length)})
			if settings.ImportedCalendar.permits(span) && !ConflictsWith(span, blocks) {
				slots = append(slots, at)
			}
		}
	}
	slices.Reverse(slots)
	return slots, nil
}
