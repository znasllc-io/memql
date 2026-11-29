package recoverybundle

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Retention (design record section 4, "Retention"): bundles are kept as long
// as the database's backups, by the ObjectStore's own retentionPolicy, with
// two floors no age overrides. The bundle just written is never deleted, and
// neither are the newest seven sealed with the key the owner holds (the
// newest seven overall while no expected key is configured), so a cluster
// whose master key stopped being the owner's keeps the last bundles the owner
// can open for as long as the mismatch stands, however long that is.

// keepNewest is how many of the newest bundles no age deletes.
const keepNewest = 7

// retentionPolicy is barman's grammar for spec.retentionPolicy, which the
// ObjectStore CRD enforces: a whole number of days, weeks or months, without
// a leading zero.
var retentionPolicy = regexp.MustCompile(`^([1-9][0-9]*)([dwm])$`)

// retentionUnits counts a month as 31 days, so a month of retention never
// keeps less than a calendar month of bundles.
var retentionUnits = map[string]time.Duration{
	"d": 24 * time.Hour,
	"w": 7 * 24 * time.Hour,
	"m": 31 * 24 * time.Hour,
}

// ParseRetention reads a retention in barman's grammar, the ObjectStore's
// spec.retentionPolicy or the --retention flag. A value it cannot read is an
// error, and the caller deletes nothing on one (design record section 4: "a
// value the job cannot parse deletes nothing and is reported"), so a typo can
// never shorten what is kept.
func ParseRetention(s string) (time.Duration, error) {
	m := retentionPolicy.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("retention %q is not barman's form, a whole number of days, weeks or months such as 30d, 4w or 1m (^[1-9][0-9]*[dwm]$)", s)
	}
	unit := retentionUnits[m[2]]
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("retention %q is longer than the job can count (about 292 years)", s)
	}
	return time.Duration(n) * unit, nil
}

// PlanRetention names the bundles to delete, oldest first: those older than
// retention, less the two floors. It deletes nothing when retention is zero or
// negative.
//
// Only blobs named the way BlobName names a bundle are considered
// (bundleName), so nothing else a person puts in the container is ever
// deleted, a file that merely ends in .mrb included, and only those with a
// known creation time: an age the service did not report cannot be judged, so
// such a blob is kept and takes none of the seven places. Age and order are
// the service's creation time (BlobInfo.Created), ties broken by name.
//
// With expectedFingerprint set, the seven are the newest bundles whose
// keyfingerprint metadata equals it (in any case). A bundle with no
// keyfingerprint belongs to no key: it is never one of the seven, and it ages
// out by the window like a bundle of another key. With expectedFingerprint
// empty, the seven are the newest bundles, whatever sealed them.
func PlanRetention(blobs []BlobInfo, now time.Time, retention time.Duration, expectedFingerprint, justWritten string) []string {
	if retention <= 0 {
		return nil
	}
	bundles := make([]BlobInfo, 0, len(blobs))
	for _, b := range blobs {
		if bundleName.MatchString(b.Name) && !b.Created.IsZero() {
			bundles = append(bundles, b)
		}
	}
	newestFirst := func(a, b BlobInfo) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(b.Name, a.Name))
	}
	slices.SortStableFunc(bundles, newestFirst)

	kept := map[string]bool{}
	if justWritten != "" {
		kept[justWritten] = true
	}
	for i, n := 0, 0; i < len(bundles) && n < keepNewest; i++ {
		if expectedFingerprint == "" || strings.EqualFold(bundles[i].Metadata[MetadataKeyFingerprint], expectedFingerprint) {
			kept[bundles[i].Name] = true
			n++
		}
	}

	cutoff := now.Add(-retention)
	var out []string
	for i := len(bundles) - 1; i >= 0; i-- { // oldest first
		if b := bundles[i]; !kept[b.Name] && b.Created.Before(cutoff) {
			out = append(out, b.Name)
		}
	}
	return out
}
