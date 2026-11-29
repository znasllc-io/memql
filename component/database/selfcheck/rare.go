package selfcheck

import "sort"

// rare.go -- the indexes of "MemoryNodes" whose zero scan count says nothing.
//
// An index is RARE BY DESIGN when its only reader is a check whose healthy
// outcome is that it almost never runs or finds nothing worth an index scan
// until something goes wrong, and the index is what keeps that one moment fast.
// No scans there is the system working. The check never names such an index
// as unused.
//
// The list is short on purpose. Every other index of "MemoryNodes" was read on
// 2026-11-29 against production's scan counts (14 chunks) and the readers in
// the code:
//
//   - The feature lookups (the calls, access-code, campaign, Library and work
//     run lookups) are read whenever their feature is used. No scans on an
//     installation means that feature is not used there, which is exactly what
//     the report should say: the index still costs every read its planning.
//     The lookup-table work (docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md)
//     moves most of them off the table.
//   - The failed-delivery lookup (memory_nodes_inbound_failed_lookup_idx) is
//     partial on failed deliveries, but the retry pass reads it every minute,
//     so it is scanned whether or not anything failed (648,921 scans).
//   - The work recovery index's reader moved to work_run_heads, and the
//     lookup-table record drops it; no scans on it is evidence, not design.
//   - The retention indexes are read by nightly sweeps, and the sign-in
//     session lookup by every authenticated request.
//   - An index that enforces a constraint (the primary key) is excluded by
//     rule, not by name: it is needed whatever its scans
//     (indexUsage.enforcesConstraint).
//
// A name here that no migration builds fails
// TestEveryRareByDesignIndexIsOneTheMigrationsBuild, so the list cannot go
// stale silently.

// rareRetiredTokenHash serves refresh-token reuse detection (memql#4329,
// migration 20260823000000): authActivityByRetiredHash asks whether any rotation
// retired the hash of a presented token that resolves to no live session. On a
// healthy installation nobody replays a retired token, so the index is read
// rarely or never; the moment someone does is an attack or a client bug, and
// the index is what keeps that request from scanning the largest concept in the
// table. Production read 0 scans on 2026-11-29.
const rareRetiredTokenHash = "memory_nodes_auth_activity_retired_hash_idx"

var rareByDesign = map[string]string{
	rareRetiredTokenHash: "refresh-token reuse detection: read only when a retired token is presented again",
}

// RareByDesign returns the names of the indexes never judged unused, sorted.
func RareByDesign() []string {
	names := make([]string, 0, len(rareByDesign))
	for name := range rareByDesign {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// indexUsage is one index of the hypertable, as the usage read found it.
type indexUsage struct {
	name string
	// scans is its scans since the statistics began, summed over every chunk.
	scans float64
	// copies is how many chunks carry a copy of it that the read could match
	// to it by name.
	copies int
	// oldEnough says a chunk created at least MinUnusedAge ago was created
	// after the index, so the index has existed at least that long.
	oldEnough bool
	// enforcesConstraint is a primary key, unique or exclusion index.
	enforcesConstraint bool
}

// judgeUnused splits the zero-scan indexes into those judged unused and those
// that could not be judged. An index is unused when it has no scan on any of
// its copies, every chunk's copy was counted (a copy whose name the read could
// not match would hide scans), it and the statistics are old enough to have
// seen the workload, it enforces no constraint, and it is not rare by design.
func judgeUnused(rows []indexUsage, chunks int, statsOldEnough bool) (unused, unjudged []string) {
	for _, row := range rows {
		if row.scans > 0 || row.enforcesConstraint {
			continue
		}
		if _, rare := rareByDesign[row.name]; rare {
			continue
		}
		if statsOldEnough && row.oldEnough && row.copies == chunks {
			unused = append(unused, row.name)
		} else {
			unjudged = append(unjudged, row.name)
		}
	}
	sort.Strings(unused)
	sort.Strings(unjudged)
	return unused, unjudged
}
