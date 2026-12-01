package calls

import "testing"

func TestTranscriptIDsAreDeterministicAndDistinct(t *testing.T) {
	seg := TranscriptSegmentID("room-a", 1)
	if seg != TranscriptSegmentID("room-a", 1) {
		t.Fatalf("segment id is not deterministic")
	}
	del := TranscriptDeliveryID("room-a", "key-a")
	if del != TranscriptDeliveryID("room-a", "key-a") {
		t.Fatalf("delivery id is not deterministic")
	}
	ids := map[string]string{
		"segment":                 seg,
		"segment other room":      TranscriptSegmentID("room-b", 1),
		"segment other sequence":  TranscriptSegmentID("room-a", 2),
		"delivery":                del,
		"delivery other room":     TranscriptDeliveryID("room-b", "key-a"),
		"delivery other key":      TranscriptDeliveryID("room-a", "key-b"),
		"delivery boundary shift": TranscriptDeliveryID("room-", "a-key-a"),
	}
	seen := map[string]string{}
	for name, id := range ids {
		if !ValidWorkflowID(id) {
			t.Errorf("%s id %q is not a valid workflow id", name, id)
		}
		if other, dup := seen[id]; dup {
			t.Errorf("%s and %s share id %q", name, other, id)
		}
		seen[id] = name
	}
}

// A part receipt's id is the delivery id, "p" and the part number: letters and digits only, so
// the engine composes "<concept>:<id>" for it, and the same in integrations/calls, which writes
// the receipts, and component/retention, which deletes them at the deadline (E8 fix round, M6).
// A copy's parts are reserved together in one minute's window, so the part bound the purge
// derives up to is that window.
func TestTranscriptPartReceiptIDsAreTheDeliveryIDAndThePart(t *testing.T) {
	del := TranscriptDeliveryID("room-a", "key-a")
	if got := TranscriptPartReceiptID("room-a", "key-a", 1); got != del+"p1" {
		t.Fatalf("part 1's receipt id is %q, want %q", got, del+"p1")
	}
	if got := TranscriptPartReceiptID("room-a", "key-a", TranscriptMailPartLimit); got != del+"p30" {
		t.Fatalf("the last part's receipt id is %q, want %q", got, del+"p30")
	}
	seen := map[string]bool{}
	for _, id := range []string{TranscriptPartReceiptID("room-a", "key-a", 1), TranscriptPartReceiptID("room-a", "key-a", 2), TranscriptPartReceiptID("room-a", "key-b", 1), TranscriptPartReceiptID("room-b", "key-a", 1), del} {
		if !ValidWorkflowID(id) {
			t.Errorf("receipt id %q is not a valid workflow id", id)
		}
		if seen[id] {
			t.Errorf("two receipts share id %q", id)
		}
		seen[id] = true
	}
	if TranscriptMailPartLimit != TranscriptMailSiteMinute || TranscriptMailPartLimit > TranscriptMailSiteDay {
		t.Fatalf("a copy's parts must fit one minute's window of the site's transcript mail budget")
	}
}

func TestTranscriptConstantsAreTheDesignValues(t *testing.T) {
	if TranscriptCloseDelay.Minutes() != 10 || TranscriptRetention.Hours() != 720 || TranscriptSegmentLimit != 10000 || TranscriptTextLimit != 524288 || TranscriptReaderLimit != 1000 || TranscriptReadPage != 200 || TranscriptMailPartBytes != 196608 {
		t.Fatalf("a transcript constant drifted from the design record")
	}
}

// Design 2026-11-29-transcripts section 2 and the plan ruling: an accepted transcript
// notice version is checked for shape only, like the human terms version.
func TestValidTranscriptNoticeIsShapeOnly(t *testing.T) {
	for _, ok := range []string{"2026-11-30", "v2", "an outdated client's version"} {
		if !ValidTranscriptNotice(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	long := ""
	for range 65 {
		long += "x"
	}
	for _, bad := range []string{"", " 2026-11-30", "2026-11-30 ", "2026\n11-30", "2026\x0011", long} {
		if ValidTranscriptNotice(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	// Sixty-four runes is the bound, not sixty-four bytes.
	wide := ""
	for range 64 {
		wide += "é"
	}
	if !ValidTranscriptNotice(wide) {
		t.Errorf("sixty-four runes refused")
	}
}
