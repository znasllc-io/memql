package calls

// Processing consent is scoped to one actual admission, not merely a cookie or
// account. Re-entering a room changes Identity and resets every opt-in.
//
// TRANSCRIPTION IS NOT A CONSENT (design 2026-11-29-transcripts, sections 2 and 3). A
// call's speech is transcribed exactly when the call is transcribed, under the agreement
// every seat gives at its join; a call that is not transcribed processes no speech at
// all. A consent carries the two choices left to each person: camera and screen safety
// checks, and text tone (which reads the transcript, so it needs a transcribed call). The
// host and agent routes decode strictly, so a body still naming `transcription` is
// refused as invalid rather than silently ignored.
type ProcessingConsentRequest struct {
	RoomID   string `json:"roomId"`
	Identity string `json:"identity"`
	Revision string `json:"revision"`
	Safety   bool   `json:"safety"`
	Insights bool   `json:"insights"`
}
type ProcessingConsent struct {
	Revision string `json:"revision"`
	Safety   bool   `json:"safety"`
	Insights bool   `json:"insights"`
}

// A speaker is a seat whose media the call's live processing lease holds now, or whose
// speech departed that lease less than ProcessingSpeechGrace ago (a departure is not a
// withdrawal, so a departed speaker's last captions still show), as the lease's last renewal
// recorded it: one speaker per seat and per media identity. Transcription says the lease
// transcribes the seat's speech (ConsentRevision "0" when the seat never saved a processing
// choice); Insights says its text tone is analysed, which needs Transcription. A seat is
// listed from the renewal that leases its track, at most one renewal after it is admitted.
type ProcessingSpeaker struct {
	Seat            string `json:"seat"`
	Identity        string `json:"identity"`
	ConsentRevision string `json:"consentRevision"`
	Transcription   bool   `json:"transcription"`
	Insights        bool   `json:"insights"`
}

// Transcription says this call's speech is transcribed now: a transcribed call whose
// transcript is open (a host stop turns it off for good). Insights says text tone may be
// chosen, which needs Transcription.
type ProcessingCapabilities struct {
	Safety        bool `json:"safety"`
	Transcription bool `json:"transcription"`
	Insights      bool `json:"insights"`
}
type ProcessingStatus struct {
	Reason       string                 `json:"reason,omitempty"`
	Capabilities ProcessingCapabilities `json:"capabilities"`
	Available    bool                   `json:"available"`
	Eligible     bool                   `json:"eligible"`
	Active       bool                   `json:"active"`
	// Epoch is the room's counter: at least every leased track's own epoch.
	Epoch    int64               `json:"epoch"`
	Consent  ProcessingConsent   `json:"consent"`
	Speakers []ProcessingSpeaker `json:"speakers"`
}
