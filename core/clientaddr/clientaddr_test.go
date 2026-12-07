package clientaddr

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// The edge and the bff attribute a request to an address by one rule: the
// right-most valid X-Forwarded-For entry, the one the hop in front wrote, else
// the peer. Every entry to its left is the caller's own claim.
func TestFromForwardedTakesTheRightMostEntryElseThePeer(t *testing.T) {
	const pod = "10.244.3.17:51234"
	for _, tc := range []struct {
		name  string
		lines []string
		peer  string
		want  string
	}{
		{"the one entry an ingress that replaces the header writes", []string{"203.0.113.7"}, pod, "203.0.113.7"},
		{"the entry an ingress that appends wrote, not the caller's", []string{"192.0.2.1, 203.0.113.7"}, pod, "203.0.113.7"},
		{"a later header line over an earlier one", []string{"192.0.2.1", "203.0.113.7"}, pod, "203.0.113.7"},
		{"an empty trailing entry is skipped", []string{"203.0.113.7, "}, pod, "203.0.113.7"},
		{"no header: the peer", nil, pod, "10.244.3.17"},
		{"a bare peer host", nil, "10.244.3.17", "10.244.3.17"},
		{"a right-most entry that is no address: the peer, not the entry to its left", []string{"203.0.113.7, unknown"}, pod, "10.244.3.17"},
		{"a zoned entry: the peer", []string{"fe80::1%eth0"}, pod, "10.244.3.17"},
		{"the peer's own zone is dropped", nil, "[fe80::1%eth0]:443", "fe80::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FromForwarded(tc.lines, tc.peer)
			if !ok || got.String() != tc.want {
				t.Fatalf("FromForwarded(%q, %q) = %v, %v; want %s", tc.lines, tc.peer, got, ok, tc.want)
			}
		})
	}
	t.Run("nothing yields an address", func(t *testing.T) {
		if got, ok := FromForwarded([]string{"unknown"}, ""); ok {
			t.Fatalf("FromForwarded with no address anywhere = %v, true; want false", got)
		}
	})
}

func TestFromRequestReadsEveryForwardedLineAndThePeer(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.244.3.17:51234"
	r.Header.Add("X-Forwarded-For", "192.0.2.1")
	r.Header.Add("X-Forwarded-For", "198.51.100.9, 203.0.113.7")
	if got, ok := FromRequest(r); !ok || got.String() != "203.0.113.7" {
		t.Fatalf("FromRequest = %v, %v; want 203.0.113.7", got, ok)
	}
}

// A BRIDGE VOUCHES FOR AN ADDRESS ONLY INSIDE ITS OWN PROCESS. The value
// carries this process's key, so a caller who opens a stream from anywhere
// else, and writes the metadata key itself, is vouched for by nobody.
func TestAVouchIsTakenOnlyFromThisProcess(t *testing.T) {
	visitor := netip.MustParseAddr("203.0.113.7")
	t.Run("this process's vouch", func(t *testing.T) {
		got, ok := Vouched([]string{Vouch(visitor)})
		if !ok || got != visitor {
			t.Fatalf("Vouched(Vouch(%s)) = %v, %v", visitor, got, ok)
		}
	})
	t.Run("an IPv4-mapped address is vouched for as IPv4", func(t *testing.T) {
		got, ok := Vouched([]string{Vouch(netip.MustParseAddr("::ffff:203.0.113.7"))})
		if !ok || got != visitor {
			t.Fatalf("Vouched(Vouch(::ffff:203.0.113.7)) = %v, %v; want %s", got, ok, visitor)
		}
	})
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{"no value", nil},
		{"another key, as from another process or a caller", []string{strings.Repeat("A", len(processKey)) + " 203.0.113.7"}},
		{"a prefix of the key", []string{processKey[:len(processKey)-1] + " 203.0.113.7"}},
		{"the address alone", []string{"203.0.113.7"}},
		{"the key alone", []string{processKey}},
		{"the key and no address", []string{processKey + " unknown"}},
		{"the key and a zoned address", []string{processKey + " fe80::1%eth0"}},
		{"a second value beside the vouch", []string{Vouch(visitor), "198.51.100.9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := Vouched(tc.values); ok {
				t.Fatalf("Vouched(%q) = %v, true; want nothing vouched", tc.values, got)
			}
		})
	}
}
