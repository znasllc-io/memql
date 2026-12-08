package telephony

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestMessagePartEstimates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		want int
	}{
		{"", 0},
		{"hello", 1},
		{string(make([]rune, 0)), 0},
		{strings.Repeat("1", 160), 1},
		{strings.Repeat("1", 161), 2},
		{"{", 1},
		{strings.Repeat("1", 159) + "{", 2},
		{strings.Repeat("😀", 35), 1},
		{strings.Repeat("😀", 35), 1},
		{strings.Repeat("😀", 36), 2},
	} {
		if got := EstimateMessageParts(tc.text); got != tc.want {
			t.Errorf("EstimateMessageParts length %d = %d, want %d", len(tc.text), got, tc.want)
		}
	}
}

func TestParseDecimalMicros(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{"0": "0", "1": "1000000", "0.0051": "5100", "12.345678": "12345678", " 0.01 ": "10000"} {
		got, err := ParseDecimalMicros(input)
		if err != nil || got == 0 && want != "0" {
			t.Fatalf("ParseDecimalMicros(%q): got %d, err %v", input, got, err)
		}
		if formatted := strconv.FormatInt(got, 10); formatted != want {
			t.Errorf("ParseDecimalMicros(%q) = %s, want %s", input, formatted, want)
		}
	}
	for _, input := range []string{"", "-1", "1e3", "0.0000001", "x", "1.2.3"} {
		if _, err := ParseDecimalMicros(input); err == nil {
			t.Errorf("ParseDecimalMicros(%q) accepted", input)
		}
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"+15551234567", "+442071234567"} {
		if !ValidE164(value) {
			t.Errorf("valid address refused: %s", value)
		}
	}
	for _, value := range []string{"", "+0555123", "15551234567", "+1 555 123 4567", "+15551234567890123456"} {
		if ValidE164(value) {
			t.Errorf("invalid address accepted: %s", value)
		}
	}
	if err := ValidateMessageInput(MessageInput{From: "+15551234567", To: "+15557654321", Text: "hello", IdempotencyKey: "message-1"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMessageInput(MessageInput{From: "+15551234567", To: "+15557654321", Text: "", IdempotencyKey: "message-1"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty SMS accepted: %v", err)
	}
	if !ValidMediaURLs([]string{"https://cdn.example.com/a.png"}) || ValidMediaURLs([]string{"http://cdn.example.com/a.png"}) {
		t.Fatal("media URL policy is wrong")
	}
}

func TestUncertainClassification(t *testing.T) {
	t.Parallel()
	cause := errors.New("connection lost")
	err := Uncertain(cause)
	if !IsUncertain(err) || !errors.Is(err, cause) {
		t.Fatalf("uncertain error does not preserve its cause: %v", err)
	}
	if IsUncertain(cause) || Uncertain(nil) != nil {
		t.Fatal("ordinary error became uncertain")
	}
}
