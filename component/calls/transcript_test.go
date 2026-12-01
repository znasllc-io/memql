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
