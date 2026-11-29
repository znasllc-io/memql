package recoverybundle

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseRetention(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{"30d", 720 * time.Hour},
		{"7d", 168 * time.Hour},
		{"2w", 336 * time.Hour},
		{"1m", 744 * time.Hour}, // barman counts a month as 31 days
		{"1d", 24 * time.Hour},
		{"12w", 12 * 7 * 24 * time.Hour},
		{"106751d", 106751 * 24 * time.Hour}, // the longest a time.Duration holds
	} {
		got, err := ParseRetention(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseRetention(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"0d", "30", "30h", "", "d", " 30d", "30d ", "-1d", "+1d", "1.5d", "030d", "30D", "1y",
		"106752d", "99999999999999999999d", "٣٠d",
	} {
		if got, err := ParseRetention(in); err == nil {
			t.Errorf("ParseRetention(%q) = %v, want an error", in, got)
		}
	}
}

func TestParseRetentionErrorNamesTheGrammar(t *testing.T) {
	_, err := ParseRetention("30h")
	if err == nil || !strings.Contains(err.Error(), `"30h"`) || !strings.Contains(err.Error(), "[dwm]") {
		t.Fatalf("ParseRetention(30h) = %v, want an error quoting the value and naming barman's form", err)
	}
}

var retentionNow = time.Date(2026, 11, 26, 3, 16, 40, 0, time.UTC)

// bundleAt is a bundle sealed at created, labelled with fingerprint unless it
// is empty.
func bundleAt(created time.Time, fingerprint string) BlobInfo {
	b := BlobInfo{Name: BlobName(created, created.Add(-10*time.Minute).Format("20060102T150405"), 1), Created: created, Size: 4096}
	if fingerprint != "" {
		b.Metadata = map[string]string{MetadataKeyFingerprint: fingerprint, MetadataBackupID: "x", MetadataCreatedAt: created.Format(time.RFC3339)}
	}
	return b
}

// agedBundles is n bundles, the newest newest old and each older one a step
// older.
func agedBundles(n int, newest, step time.Duration, fingerprint string) []BlobInfo {
	out := make([]BlobInfo, 0, n)
	for i := range n {
		out = append(out, bundleAt(retentionNow.Add(-newest-time.Duration(i)*step), fingerprint))
	}
	return out
}

// namesOf lists the blobs' names, oldest first, the order PlanRetention
// returns them in.
func namesOf(blobs ...BlobInfo) []string {
	sorted := slices.Clone(blobs)
	slices.SortFunc(sorted, func(a, b BlobInfo) int { return a.Created.Compare(b.Created) })
	out := make([]string, len(sorted))
	for i, b := range sorted {
		out[i] = b.Name
	}
	return out
}

const (
	fpExpected = "0123456789abcdef"
	fpOther    = "fedcba9876543210"
)

func TestPlanRetentionWindow(t *testing.T) {
	day := 24 * time.Hour
	blobs := agedBundles(40, time.Hour, day, fpExpected) // 1 hour old, then a day older each
	want := namesOf(blobs[30:]...)                       // every bundle over 30 days old
	for _, expected := range []string{"", fpExpected} {
		got := PlanRetention(blobs, retentionNow, 30*day, expected, blobs[0].Name)
		if !slices.Equal(got, want) {
			t.Errorf("expected key %q: PlanRetention = %v, want the 10 oldest %v", expected, got, want)
		}
	}
	// Exactly the retention old is not older than it.
	edge := []BlobInfo{bundleAt(retentionNow.Add(-30*day), fpExpected)}
	edge = append(edge, agedBundles(7, time.Hour, time.Hour, fpExpected)...)
	if got := PlanRetention(edge, retentionNow, 30*day, fpExpected, ""); len(got) != 0 {
		t.Errorf("a bundle exactly as old as the retention was planned for deletion: %v", got)
	}
}

func TestPlanRetentionKeepsNewestSeven(t *testing.T) {
	blobs := agedBundles(10, 60*24*time.Hour, time.Hour, fpExpected) // all 60 days old
	if got, want := PlanRetention(blobs, retentionNow, 30*24*time.Hour, "", blobs[0].Name), namesOf(blobs[7:]...); !slices.Equal(got, want) {
		t.Errorf("PlanRetention = %v, want only the 3 oldest %v", got, want)
	}
	// The bundle just written is never deleted, however it sorts, and it is
	// kept on top of the newest seven.
	oldest := blobs[9]
	got := PlanRetention(blobs, retentionNow, 30*24*time.Hour, "", oldest.Name)
	if want := namesOf(blobs[7:9]...); !slices.Equal(got, want) {
		t.Errorf("with the oldest just written: PlanRetention = %v, want %v", got, want)
	}
	// With no expected key, the newest seven are counted whatever key, or no
	// key, sealed them.
	mixed := agedBundles(10, 60*24*time.Hour, time.Hour, "")
	for i := range mixed {
		if i%2 == 0 {
			mixed[i].Metadata = map[string]string{MetadataKeyFingerprint: fpOther}
		}
	}
	if got, want := PlanRetention(mixed, retentionNow, 30*24*time.Hour, "", ""), namesOf(mixed[7:]...); !slices.Equal(got, want) {
		t.Errorf("mixed keys, none expected: PlanRetention = %v, want %v", got, want)
	}
}

func TestPlanRetentionKeepsExpectedKeysNewestSeven(t *testing.T) {
	day := 24 * time.Hour
	expected := agedBundles(20, 40*day, day, fpExpected) // 40 to 59 days old
	other := agedBundles(5, time.Hour, day, fpOther)     // the cluster's key since the mismatch began
	blobs := append(slices.Clone(other), expected...)
	got := PlanRetention(blobs, retentionNow, 30*day, fpExpected, other[0].Name)
	if want := namesOf(expected[7:]...); !slices.Equal(got, want) {
		t.Errorf("PlanRetention = %v, want all but the newest 7 of the expected key %v", got, want)
	}

	// Bundles of another key, or of none, are not protected by count: they
	// age out by the window like any other.
	staleOther := agedBundles(3, 35*day, day, fpOther)
	unlabelledOld := bundleAt(retentionNow.Add(-50*day-12*time.Hour), "")
	unlabelledNew := bundleAt(retentionNow.Add(-5*day), "")
	blobs = append(blobs, staleOther...)
	blobs = append(blobs, unlabelledOld, unlabelledNew)
	got = PlanRetention(blobs, retentionNow, 30*day, fpExpected, other[0].Name)
	want := namesOf(append(append(slices.Clone(expected[7:]), staleOther...), unlabelledOld)...)
	if !slices.Equal(got, want) {
		t.Errorf("with stale bundles of another key and of none: PlanRetention = %v, want %v", got, want)
	}

	// The expected fingerprint matches whatever its case.
	got = PlanRetention(expected, retentionNow, 30*day, strings.ToUpper(fpExpected), "")
	if want := namesOf(expected[7:]...); !slices.Equal(got, want) {
		t.Errorf("an upper-case expected fingerprint: PlanRetention = %v, want %v", got, want)
	}
}

func TestPlanRetentionDeletesNothingWithoutAPositiveRetention(t *testing.T) {
	blobs := agedBundles(20, 400*24*time.Hour, 24*time.Hour, fpExpected)
	for _, r := range []time.Duration{0, -time.Hour} {
		if got := PlanRetention(blobs, retentionNow, r, "", ""); len(got) != 0 {
			t.Errorf("retention %v planned %d deletions", r, len(got))
		}
	}
}

func TestPlanRetentionLeavesWhatIsNotABundleOrHasNoAge(t *testing.T) {
	day := 24 * time.Hour
	blobs := agedBundles(8, 60*day, day, fpExpected)
	notABundle := BlobInfo{Name: "README.txt", Created: retentionNow.Add(-90 * day)}
	noAge := bundleAt(retentionNow.Add(-90*day), fpExpected)
	noAge.Created = time.Time{}
	got := PlanRetention(append(blobs, notABundle, noAge), retentionNow, 30*day, fpExpected, "")
	// One deletion: the oldest of the eight. A blob of no known age is never
	// deleted and does not take one of the seven places.
	if want := namesOf(blobs[7]); !slices.Equal(got, want) {
		t.Errorf("PlanRetention = %v, want %v", got, want)
	}
}

// Retention deletes only what the job names: a file a person put in the
// container is never deleted, even when it ends in .mrb and is old.
func TestPlanRetentionLeavesOtherNamesAlone(t *testing.T) {
	day := 24 * time.Hour
	old := retentionNow.Add(-90 * day)
	blobs := []BlobInfo{
		{Name: "copy-of-a-bundle.mrb", Created: old},
		{Name: "2026-08-01T031640Z--20260801T030006.mrb.bak", Created: old},
		{Name: "nested/2026-08-01T031640Z--none.mrb", Created: old},
		{Name: BlobName(old, "20260801T030006", 1), Created: old},
	}
	// Seven recent bundles, so the old one is not among the newest seven.
	for i := 0; i < 7; i++ {
		c := retentionNow.Add(-time.Duration(i) * time.Hour)
		blobs = append(blobs, BlobInfo{Name: BlobName(c, "", 1), Created: c})
	}
	got := PlanRetention(blobs, retentionNow, 30*day, "", "")
	want := []string{BlobName(old, "20260801T030006", 1)}
	if !slices.Equal(got, want) {
		t.Fatalf("PlanRetention = %q, want only the job's own bundles past the window: %q", got, want)
	}
}
