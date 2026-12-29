package app

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"
)

const (
	linkLife        = 15 * time.Minute
	sessionLife     = 30 * 24 * time.Hour
	maxCodeAttempts = 5
	sendGap         = time.Minute // between emails to one guest
	maxSendsHour    = 5           // to one guest
	maxSendsDay     = 10          // to one guest
	maxSendsAllDay  = 95          // to everyone; Resend's free plan stops at 100
)

// ErrBadSignIn covers every failed sign-in, so the reason tells an attacker
// nothing.
var ErrBadSignIn = errors.New("That didn't work. The link or code may be wrong, used or more than 15 minutes old. Ask for a new one.")

var errSlowDown = errors.New("too many sign-in emails")

func newSecret() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails: it crashes the program instead
	return base64.RawURLEncoding.EncodeToString(b)
}

func newCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%06d", n)
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// CreateLogin makes a fresh link and code for a guest and cancels their old
// ones. The code only works in the browser that asked for it, identified by
// the browser secret; the link works anywhere. limited applies the limits that
// stop people flooding a guest's inbox.
func (s *Store) CreateLogin(guestID int64, browser string, now time.Time, limited bool) (token, code string, err error) {
	token, code = newSecret(), newCode()
	err = s.tx(func(tx *sql.Tx) error {
		if limited {
			t := now.Unix()
			if _, err := tx.Exec(`DELETE FROM sends WHERE at <= ?`, t-86400); err != nil {
				return err
			}
			var gap, hour, day, all int
			err := tx.QueryRow(`SELECT count(CASE WHEN guest_id = ?1 AND at > ?2 THEN 1 END), count(CASE WHEN guest_id = ?1 AND at > ?3 THEN 1 END),
				count(CASE WHEN guest_id = ?1 THEN 1 END), count(*) FROM sends`, guestID, t-int64(sendGap.Seconds()), t-3600).Scan(&gap, &hour, &day, &all)
			if err != nil {
				return err
			}
			if gap > 0 || hour >= maxSendsHour || day >= maxSendsDay || all >= maxSendsAllDay {
				return errSlowDown
			}
			if _, err := tx.Exec(`INSERT INTO sends VALUES (?, ?)`, guestID, t); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT OR REPLACE INTO login_tokens (guest_id, token_hash, code_hash, browser_hash, expires) VALUES (?, ?, ?, ?, ?)`,
			guestID, hash(token), hash(code), hash(browser), now.Add(linkLife).Unix())
		return err
	})
	return token, code, err
}

// PeekLink says whose link this is without using it up, because email
// scanners open links before people do.
func (s *Store) PeekLink(token string, now time.Time) (Guest, error) {
	g, err := oneGuest(s.db, `WHERE removed = 0 AND id = (SELECT guest_id FROM login_tokens WHERE token_hash = ? AND expires > ?)`, hash(token), now.Unix())
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrBadSignIn
	}
	return g, err
}

// UseLink swaps a link for a session. It works once.
func (s *Store) UseLink(token string, now time.Time) (session string, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		var guestID int64
		err := tx.QueryRow(`DELETE FROM login_tokens WHERE token_hash = ? AND expires > ? RETURNING guest_id`, hash(token), now.Unix()).Scan(&guestID)
		if err != nil {
			return signInErr(err)
		}
		session, err = newSession(tx, guestID, now)
		return err
	})
	return session, err
}

// UseCode swaps a six-digit code for a session. After five wrong tries the
// code is dead, though the link still works.
func (s *Store) UseCode(browser, code string, now time.Time) (session string, err error) {
	var result error
	err = s.tx(func(tx *sql.Tx) error {
		var guestID int64
		var want string
		var attempts int
		err := tx.QueryRow(`SELECT guest_id, code_hash, attempts FROM login_tokens WHERE browser_hash = ? AND expires > ?`, hash(browser), now.Unix()).Scan(&guestID, &want, &attempts)
		if err != nil {
			return signInErr(err)
		}
		if attempts >= maxCodeAttempts {
			return ErrBadSignIn
		}
		if subtle.ConstantTimeCompare([]byte(hash(code)), []byte(want)) != 1 {
			result = ErrBadSignIn // returned after the attempt is committed
			_, err = tx.Exec(`UPDATE login_tokens SET attempts = attempts + 1 WHERE guest_id = ?`, guestID)
			return err
		}
		if _, err := tx.Exec(`DELETE FROM login_tokens WHERE guest_id = ?`, guestID); err != nil {
			return err
		}
		session, err = newSession(tx, guestID, now)
		return err
	})
	return session, errors.Join(err, result)
}

func signInErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBadSignIn
	}
	return err
}

func newSession(tx *sql.Tx, guestID int64, now time.Time) (string, error) {
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires <= ?`, now.Unix()); err != nil {
		return "", err
	}
	id := newSecret()
	_, err := tx.Exec(`INSERT INTO sessions VALUES (?, ?, ?)`, hash(id), guestID, now.Add(sessionLife).Unix())
	return id, err
}

// SessionGuest returns who a session belongs to.
func (s *Store) SessionGuest(session string, now time.Time) (Guest, error) {
	return oneGuest(s.db, `WHERE removed = 0 AND id = (SELECT guest_id FROM sessions WHERE id_hash = ? AND expires > ?)`, hash(session), now.Unix())
}

// EndSession signs one phone out.
func (s *Store) EndSession(session string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id_hash = ?`, hash(session))
	return err
}

// SetMailStatus records whether the last sign-in email went out.
func (s *Store) SetMailStatus(guestID int64, status string) error {
	_, err := s.db.Exec(`UPDATE guests SET mail_status = ? WHERE id = ?`, status, guestID)
	return err
}
