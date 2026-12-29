package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Mailer sends sign-in emails.
type Mailer interface {
	SendSignIn(ctx context.Context, to, name, link, code string) error
}

// LogMailer prints sign-in details instead of emailing them. For development.
type LogMailer struct{}

// SendSignIn logs the link and code.
func (LogMailer) SendSignIn(_ context.Context, to, _, link, code string) error {
	slog.Info("sign-in email (not sent)", "to", to, "link", link, "code", code)
	return nil
}

// Resend sends email through resend.com.
type Resend struct {
	Key, From string
	URL       string // defaults to the real API
	Client    *http.Client
}

// SendSignIn emails a link and code, trying up to three times.
func (m Resend) SendSignIn(ctx context.Context, to, name, link, code string) error {
	text := fmt.Sprintf("Hi %s,\n\nTap this link to sign in to Cheese Night:\n%s\n\nIf it opens in the wrong browser, type this code on the page where you asked for the link: %s\n\nThe link and code work once and expire in 15 minutes. If you didn't ask for this, you can ignore it.\n", name, link, code)
	var html bytes.Buffer
	if err := pages.ExecuteTemplate(&html, "email", map[string]string{"Name": name, "Link": link, "Code": code}); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"from": m.From, "to": []string{to}, "subject": "Your Cheese Night sign-in link", "text": text, "html": html.String()})
	if err != nil {
		return err
	}
	url := m.URL
	if url == "" {
		url = "https://api.resend.com/emails"
	}
	once := hash(link) // lets Resend spot a retry of the same email
	for try := 0; ; try++ {
		var retry bool
		retry, err = m.post(ctx, url, once, body)
		if err == nil || !retry || try == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try+1) * time.Second):
		}
	}
}

func (m Resend) post(ctx context.Context, url, once string, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+m.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", once)
	req.Header.Set("User-Agent", "cheese-night/1.0")
	res, err := m.Client.Do(req)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		return false, nil
	}
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 500))
	return res.StatusCode == 429 || res.StatusCode >= 500, fmt.Errorf("resend answered %d: %s", res.StatusCode, msg)
}
