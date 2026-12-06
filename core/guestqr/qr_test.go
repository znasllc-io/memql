package guestqr

import (
	"bytes"
	"strings"
	"testing"
)

func TestGuestInvitationPNG(t *testing.T) {
	link := "https://calls.example/#j=" + strings.Repeat("g", 32)
	png, err := PNG(link)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(png, []byte{137, 80, 78, 71, 13, 10, 26, 10}) {
		t.Fatal("not a PNG")
	}
	for _, invalid := range []string{"", "http://calls.example/#j=" + strings.Repeat("g", 32), link + "&h=host-secret", "https://calls.example/#j=short", "https://calls.example/?h=host-secret#j=" + strings.Repeat("g", 32)} {
		if _, err := PNG(invalid); !errorsIsInvalid(err) {
			t.Fatalf("invalid invitation %q was accepted or failed differently", invalid)
		}
	}
}

func errorsIsInvalid(err error) bool { return err == ErrInvalid }
