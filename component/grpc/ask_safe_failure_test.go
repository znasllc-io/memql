package memql

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

func TestAskUnexpectedFailureReturnsSearchableReferenceAndLogsCause(t *testing.T) {
	stream := newRecordingClientStream(context.Background())
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	s := &streamSession{service: &service{logger: log}, stream: stream, logger: log}
	s.handleAskStream(context.Background(), "turn", "message", &memqlv1.AiChatMsg{
		RequestId: "turn", ConversationId: "conversation", Stream: true,
		Messages: []*memqlv1.AiChatMessage{{Role: "user", Content: "hello"}},
	})
	sent := stream.snapshot()
	require.Len(t, sent, 1)
	problem := sent[0].GetQueryError().GetError()
	require.Equal(t, "The request could not be completed.", problem.GetMessage())
	ref := problem.GetMetadata()["errorId"]
	require.Regexp(t, "^ERR-[0-9a-f]{6}$", ref)
	require.Contains(t, logs.String(), ref)
	require.Contains(t, logs.String(), "signed-in person")
}
