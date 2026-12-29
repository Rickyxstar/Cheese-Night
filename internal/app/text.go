package app

import (
	"errors"
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxPersonName = 24
	maxItemName   = 60
	maxNote       = 140
)

var (
	errBadText  = errors.New("That has characters the app can't use. Try typing it again.")
	errBadEmail = errors.New("That doesn't look like an email address.")
)

// cleanText tidies something a person typed. HTML is left alone here because
// the templates escape it. What goes is anything that could break the layout
// for everyone else: control characters, text-direction tricks, and piles of
// accents stacked on one letter.
func cleanText(s string, limit int) (string, error) {
	if !utf8.ValidString(s) {
		return "", errBadText
	}
	var b strings.Builder
	marks := 0
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			r = ' '
			marks = 0
		case r == '\u200d' || r == '\ufe0f': // these join and style emoji
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r), r == '\u3164', r == '\u115f', r == '\u1160', r == '\u2800':
			return "", errBadText
		case unicode.Is(unicode.M, r):
			if marks++; marks > 3 {
				continue
			}
		default:
			marks = 0
		}
		b.WriteRune(r)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if strings.Trim(out, "\u200d\ufe0f ") == "" {
		return "", nil
	}
	if utf8.RuneCountInString(out) > limit {
		return "", errors.New("That's too long. Keep it under " + itoa(limit) + " characters.")
	}
	return out, nil
}

// cleanEmail checks and normalises an address, so Priya@Example.com and
// priya@example.com are the same guest.
func cleanEmail(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 {
		return "", errBadEmail
	}
	for _, r := range s {
		if r <= ' ' || r > '~' {
			return "", errBadEmail
		}
	}
	if at := strings.LastIndexByte(s, '@'); !strings.Contains(s[at:], ".") {
		return "", errBadEmail
	}
	return s, nil
}

// CleanHost checks the host's details from the configuration.
func CleanHost(name, email string) (string, string, error) {
	n, err := cleanText(name, maxPersonName)
	if err != nil || n == "" {
		return "", "", errors.New("HOST_NAME must be a short, plain name")
	}
	e, err := cleanEmail(email)
	if err != nil {
		return "", "", errors.New("HOST_EMAIL must be the host's email address")
	}
	return n, e, nil
}
