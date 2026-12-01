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
