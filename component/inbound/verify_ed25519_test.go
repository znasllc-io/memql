package inbound

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestEd25519TimestampBodyVerification(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"data":{"event_type":"message.received"}}`)
	timestamp := strconv.FormatInt(now.Unix(), 10)
	signature := ed25519.Sign(private, []byte(timestamp+"|"+string(body)))
	src := SourceConfig{Scheme: SchemeEd25519TimestampBody, Secret: base64.StdEncoding.EncodeToString(public), SignatureHeader: "telnyx-signature-ed25519", TimestampHeader: "telnyx-timestamp"}
	header := http.Header{}
	header.Set("telnyx-signature-ed25519", base64.StdEncoding.EncodeToString(signature))
	header.Set("telnyx-timestamp", timestamp)
	verified, err := verify(src, header, body, now, 5*time.Minute)
	if err != nil || !verified {
		t.Fatalf("valid signature = %v, %v", verified, err)
	}
	header.Set("telnyx-signature-ed25519", base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte("wrong"))))
	if _, err := verify(src, header, body, now, 5*time.Minute); err == nil {
		t.Fatal("invalid signature accepted")
	}
	header.Set("telnyx-signature-ed25519", base64.StdEncoding.EncodeToString(signature))
	header.Set("telnyx-timestamp", strconv.FormatInt(now.Add(-time.Hour).Unix(), 10))
	if _, err := verify(src, header, body, now, 5*time.Minute); err == nil {
		t.Fatal("stale signature accepted")
	}
}

func TestEd25519SourceConfig(t *testing.T) {
	t.Setenv("MEMQL_INBOUND_SOURCE_TELNYX_SECRET", "cHVibGljLWtleQ==")
	t.Setenv("MEMQL_INBOUND_SOURCE_TELNYX_SIGNATURE_SCHEME", SchemeEd25519TimestampBody)
	t.Setenv("MEMQL_INBOUND_SOURCE_TELNYX_SIGNATURE_HEADER", "telnyx-signature-ed25519")
	t.Setenv("MEMQL_INBOUND_SOURCE_TELNYX_TIMESTAMP_HEADER", "telnyx-timestamp")
	source, err := loadSource("telnyx")
	if err != nil || source.Scheme != SchemeEd25519TimestampBody {
		t.Fatalf("source = %+v, %v", source, err)
	}
	t.Setenv("MEMQL_INBOUND_SOURCE_TELNYX_TIMESTAMP_HEADER", "")
	if _, err := loadSource("telnyx"); err == nil {
		t.Fatal("missing timestamp header accepted")
	}
}
