package calls

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// THE NATIVE PURGE READS A STATE'S stateData BY NAME. component/retention's
// calls_transcripts.go cannot import this package's types, so it decodes the three fields
// that decide what it deletes by their JSON names: lastSequence bounds the segment ids it
// derives, emailKeys names the deliveries, and removals[].keyId/through/purged are the words a
// participant removed. A renamed field would decode there as empty: the purge would delete
// the state and leave the segments or the sealed addresses it no longer finds, or never
// purge a removal. This pins the names the encoder writes; the purge's own tests pin the same
// names on the reading side.
func TestTranscriptStateNamesThePurgeReads(t *testing.T) {
	st := &transcriptState{Status: "closed", LastSequence: 9, EmailKeys: []string{"key-a"},
		Removals: []transcriptRemoval{{KeyID: "key-b", At: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), Through: 4, Purged: true}}}
	raw, err := st.encode()
	require.NoError(t, err)
	var read struct {
		LastSequence int64    `json:"lastSequence"`
		EmailKeys    []string `json:"emailKeys"`
		Removals     []struct {
			KeyID   string `json:"keyId"`
			Through int64  `json:"through"`
			Purged  bool   `json:"purged"`
		} `json:"removals"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &read))
	require.EqualValues(t, 9, read.LastSequence)
	require.Equal(t, []string{"key-a"}, read.EmailKeys)
	require.Len(t, read.Removals, 1)
	require.Equal(t, "key-b", read.Removals[0].KeyID)
	require.EqualValues(t, 4, read.Removals[0].Through)
	require.True(t, read.Removals[0].Purged)
}
