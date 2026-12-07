package guestqr

import (
	"errors"
	"net/url"
	"regexp"

	qrcode "github.com/skip2/go-qrcode"
)

var ErrInvalid = errors.New("invalid guest invitation")
var guestToken = regexp.MustCompile(`^[a-z2-7]{32}$`)

func PNG(link string) ([]byte, error) {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "/" || parsed.RawQuery != "" {
		return nil, ErrInvalid
	}
	values, err := url.ParseQuery(parsed.Fragment)
	if err != nil || len(values) != 1 || len(values["j"]) != 1 || !guestToken.MatchString(values.Get("j")) || values.Get("h") != "" {
		return nil, ErrInvalid
	}
	png, err := qrcode.Encode(link, qrcode.High, 512)
	if err != nil || len(png) == 0 {
		return nil, ErrInvalid
	}
	return png, nil
}
