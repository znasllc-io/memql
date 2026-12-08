package memoryNodes

import (
	"sort"
	"strings"
	"testing"
)

// THE KEY LIST IS WHAT THE TRIGGERS, THE JOB AND THE READ PATH SHARE. Each key
// is one field of one concept, so the numbers, the names and the (concept,
// field, condition) triples must each be unique, and a key must never name a
// concept whose observation-only writes never become versions (HasLiveness):
// no trigger fires for such a write, so its entry could never be written.
func TestLookupKeysAreOneFieldOfOneConceptEach(t *testing.T) {
	if len(LookupKeys) != 35 {
		t.Fatalf("LookupKeys has %d keys; 20261129040000_memory_lookup_table inserts 1-32, 20261202000000_calls_private_room_code_lookup inserts 33, "+
			"20261208120000_work_run_destination_lookup inserts 34 and 20261206020000_calls_worker_credential_lookup inserts 35", len(LookupKeys))
	}
	numbers := map[int16]string{}
	names := map[string]bool{}
	triples := map[string]bool{}
	for _, k := range LookupKeys {
		if k.Key <= 0 {
			t.Errorf("key %q has number %d; numbers start at 1", k.Name, k.Key)
		}
		if other, seen := numbers[k.Key]; seen {
			t.Errorf("keys %q and %q share number %d", other, k.Name, k.Key)
		}
		numbers[k.Key] = k.Name
		if names[k.Name] {
			t.Errorf("key name %q is used twice", k.Name)
		}
		names[k.Name] = true
		if k.Concept == "" || k.Field == "" || strings.Contains(k.Field, ".") {
			t.Errorf("key %q must name a concept and one top-level field, got concept %q field %q", k.Name, k.Concept, k.Field)
		}
		triple := k.Concept + "|" + k.Field + "|" + k.partialJSON()
		if triples[triple] {
			t.Errorf("key %q repeats concept, field and condition %s", k.Name, triple)
		}
		triples[triple] = true
		if HasLiveness(k.Concept) {
			t.Errorf("key %q names %s, whose observation-only writes never become versions, so no trigger would write their entries", k.Name, k.Concept)
		}
		for _, e := range k.Partial {
			if e.Field == "" || e.Value == "" {
				t.Errorf("key %q has a condition with an empty field or value: %+v", k.Name, e)
			}
		}
	}
	for i := 1; i <= len(LookupKeys); i++ {
		if _, ok := numbers[int16(i)]; !ok {
			t.Errorf("key number %d is missing: the numbers run 1 to %d without a gap", i, len(LookupKeys))
		}
	}
}

func TestLookupKeyForFindsOnlyTheExactCondition(t *testing.T) {
	open := []LookupEquality{{Field: "status", Value: "open"}}
	if key, ok := LookupKeyFor("v1:calls:room", "mediaServerId", open); !ok || key != 30 {
		t.Fatalf("the open rooms of a media server: got key %d, %v; want 30", key, ok)
	}
	if key, ok := LookupKeyFor("v1:calls:room", "mediaServerId", nil); !ok || key != 31 {
		t.Fatalf("every room of a media server: got key %d, %v; want 31", key, ok)
	}
	if _, ok := LookupKeyFor("v1:calls:room", "mediaServerId", []LookupEquality{{Field: "status", Value: "ended"}}); ok {
		t.Fatal("a condition no key carries found a key")
	}
	if _, ok := LookupKeyFor("v1:work:step", "runId", nil); ok {
		t.Fatal("the work journal keeps its index and has no key")
	}
	if _, ok := LookupKeyFor("v1:identity:authSession", "tokenHash", nil); ok {
		t.Fatal("the sign-in session lookup keeps its index and has no key")
	}
}

// THE THREE INDEX LISTS DIVIDE TODAY'S 45 INDEXES. The job drops the 27
// lookup indexes the table replaces and the five nothing needs; the 13 left are
// the reviewed set the build gate holds new migrations to.
func TestMemoryNodesIndexListsDivideTheIndexes(t *testing.T) {
	if len(LookupTableRetiredIndexes) != 27 || len(UnneededMemoryNodesIndexes) != 5 || len(ReviewedMemoryNodesIndexes) != 13 {
		t.Fatalf("got %d retired, %d unneeded and %d reviewed indexes; want 27, 5 and 13",
			len(LookupTableRetiredIndexes), len(UnneededMemoryNodesIndexes), len(ReviewedMemoryNodesIndexes))
	}
	seen := map[string]string{}
	for list, names := range map[string][]string{"retired": LookupTableRetiredIndexes, "unneeded": UnneededMemoryNodesIndexes, "reviewed": ReviewedMemoryNodesIndexes} {
		for _, name := range names {
			if other, ok := seen[name]; ok {
				t.Errorf("index %s is both %s and %s", name, other, list)
			}
			seen[name] = list
		}
	}
	for _, kept := range []string{"memory_nodes_work_journal_lookup_idx", "memory_nodes_auth_session_hash_lookup_idx"} {
		if seen[kept] != "reviewed" {
			t.Errorf("%s must stay: its readers need an exact answer", kept)
		}
	}
	retired := append([]string(nil), LookupTableRetiredIndexes...)
	sort.Strings(retired)
	for _, name := range retired {
		if !strings.HasSuffix(name, "_lookup_idx") {
			t.Errorf("retired index %s is not a lookup index", name)
		}
	}
}
