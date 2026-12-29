package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the database driver
)

// Phases of the night, in order.
const (
	PhaseBring  = "bring"  // couples enter what they brought
	PhaseScore  = "score"  // everyone scores
	PhaseClosed = "closed" // scoring is final; only the host can see results
	PhaseShared = "shared" // everyone can see results
)

// ItemsPerCouple is two cheeses (slots 1 and 2) and one meat (slot 3).
const ItemsPerCouple = 3

const maxGuests = 40

// Errors that are safe to show to a guest.
var (
	ErrOwnItem    = errors.New("You can't score something you or your partner brought.")
	ErrNotOpen    = errors.New("Scoring isn't open, so that wasn't saved.")
	ErrLocked     = errors.New("Scoring has started, so what you brought can't change now. Ask the host if something is wrong.")
	ErrNoItem     = errors.New("That isn't on the table.")
	ErrPhase      = errors.New("The night has already moved on. Check the host page and try again.")
	ErrDuplicate  = errors.New("That email is already on the guest list.")
	ErrCoupleFull = errors.New("That couple already has two people.")
	ErrTooMany    = errors.New("The guest list is full.")
	ErrIsHost     = errors.New("The host can't be removed.")
	ErrHasScores  = errors.New("Someone has already saved a score, so scoring has to stay open.")
)

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS couples (id INTEGER PRIMARY KEY) STRICT;
CREATE TABLE IF NOT EXISTS guests (
	id INTEGER PRIMARY KEY,
	couple_id INTEGER NOT NULL REFERENCES couples(id),
	name TEXT NOT NULL,
	email TEXT NOT NULL,
	is_host INTEGER NOT NULL DEFAULT 0,
	removed INTEGER NOT NULL DEFAULT 0,
	mail_status TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS guests_email ON guests(email) WHERE removed = 0;
CREATE UNIQUE INDEX IF NOT EXISTS guests_host ON guests(is_host) WHERE is_host = 1 AND removed = 0;
CREATE TABLE IF NOT EXISTS items (
	id INTEGER PRIMARY KEY,
	couple_id INTEGER NOT NULL REFERENCES couples(id),
	slot INTEGER NOT NULL CHECK (slot BETWEEN 1 AND 3),
	name TEXT NOT NULL,
	number INTEGER UNIQUE,
	UNIQUE (couple_id, slot)
) STRICT;
CREATE TABLE IF NOT EXISTS scores (
	guest_id INTEGER NOT NULL REFERENCES guests(id),
	item_id INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	appearance INTEGER NOT NULL CHECK (appearance BETWEEN 1 AND 5),
	aroma INTEGER NOT NULL CHECK (aroma BETWEEN 1 AND 5),
	taste INTEGER NOT NULL CHECK (taste BETWEEN 1 AND 5),
	mouthfeel INTEGER NOT NULL CHECK (mouthfeel BETWEEN 1 AND 5),
	note TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (guest_id, item_id)
) STRICT;
CREATE TABLE IF NOT EXISTS login_tokens (
	guest_id INTEGER PRIMARY KEY REFERENCES guests(id),
	token_hash TEXT NOT NULL UNIQUE,
	code_hash TEXT NOT NULL,
	browser_hash TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	expires INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS sends (guest_id INTEGER NOT NULL, at INTEGER NOT NULL) STRICT;
CREATE TABLE IF NOT EXISTS sessions (
	id_hash TEXT PRIMARY KEY,
	guest_id INTEGER NOT NULL REFERENCES guests(id),
	expires INTEGER NOT NULL
) STRICT;
`

// Store owns the database. It uses a single connection, so every transaction
// runs on its own and a rule checked inside one can't be raced.
type Store struct{ db *sql.DB }

// Guest is one person on the guest list.
type Guest struct {
	ID         int64
	CoupleID   int64
	Name       string
	Email      string
	IsHost     bool
	MailStatus string
}

// Item is a cheese or a meat.
type Item struct {
	ID       int64
	CoupleID int64
	Slot     int
	Name     string
	Number   int // 0 until scoring opens
}

// Meat reports whether the item is a meat rather than a cheese.
func (i Item) Meat() bool { return i.Slot == ItemsPerCouple }

// Score is one person's scorecard for one item.
type Score struct {
	GuestID int64
	ItemID  int64
	Marks   [4]int // in the order of Categories
	Note    string
}

// Average is the scorecard's mean mark, for showing back to its author.
func (s Score) Average() string {
	return fmt.Sprintf("%.2f", float64(s.Marks[0]+s.Marks[1]+s.Marks[2]+s.Marks[3])/4)
}

// Categories are the four things every item is scored on.
var Categories = [4]string{"Appearance", "Aroma", "Taste", "Mouthfeel"}

const tasteIndex = 2

// OpenStore opens the database at path, creating it if needed.
func OpenStore(path string) (*Store, error) {
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {"foreign_keys(1)", "busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare database: %w", err)
	}
	_, err = db.Exec(`INSERT OR IGNORE INTO settings VALUES ('phase', ?), ('night', ?)`, PhaseBring, newSecret()[:12])
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error {
	var n int
	return s.db.QueryRowContext(ctx, `SELECT count(*) FROM settings`).Scan(&n)
}

func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

func collect[T any](q querier, scan func(*sql.Rows, *T) error, query string, args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := scan(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func setting(q querier, key string) (v string, err error) {
	err = q.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v, err
}

// Phase returns the current phase.
func (s *Store) Phase() (string, error) { return setting(s.db, "phase") }

const guestCols = `SELECT id, couple_id, name, email, is_host, mail_status FROM guests `

func scanGuest(r *sql.Rows, g *Guest) error {
	return r.Scan(&g.ID, &g.CoupleID, &g.Name, &g.Email, &g.IsHost, &g.MailStatus)
}

func oneGuest(q querier, where string, args ...any) (Guest, error) {
	gs, err := collect(q, scanGuest, guestCols+where, args...)
	if err == nil && len(gs) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return Guest{}, err
	}
	return gs[0], nil
}

// Guests returns everyone on the list, in the order they were added.
func (s *Store) Guests() ([]Guest, error) {
	return collect(s.db, scanGuest, guestCols+`WHERE removed = 0 ORDER BY id`)
}

// GuestByEmail finds an approved guest. The email must already be normalised.
func (s *Store) GuestByEmail(email string) (Guest, error) {
	return oneGuest(s.db, `WHERE removed = 0 AND email = ?`, email)
}

// GuestByID finds an approved guest.
func (s *Store) GuestByID(id int64) (Guest, error) {
	return oneGuest(s.db, `WHERE removed = 0 AND id = ?`, id)
}

// EnsureHost makes email the host, adding or renaming them as needed.
func (s *Store) EnsureHost(name, email string) error {
	return s.tx(func(tx *sql.Tx) error {
		// One host at a time: whoever held the role before becomes a guest.
		if _, err := tx.Exec(`UPDATE guests SET is_host = 0 WHERE is_host = 1 AND email <> ?`, email); err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE guests SET is_host = 1, name = ? WHERE email = ? AND removed = 0`, name, email)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		return insertGuest(tx, name, email, 0, true)
	})
}

func insertGuest(tx *sql.Tx, name, email string, coupleID int64, host bool) error {
	if coupleID == 0 {
		res, err := tx.Exec(`INSERT INTO couples DEFAULT VALUES`)
		if err != nil {
			return err
		}
		coupleID, _ = res.LastInsertId()
	}
	_, err := tx.Exec(`INSERT INTO guests (couple_id, name, email, is_host) VALUES (?, ?, ?, ?)`, coupleID, name, email, host)
	return err
}

// AddGuest approves an email. partnerID is the guest they came with, or 0.
func (s *Store) AddGuest(name, email string, partnerID int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var total, same int
		if err := tx.QueryRow(`SELECT count(*), count(CASE WHEN email = ? THEN 1 END) FROM guests WHERE removed = 0`, email).Scan(&total, &same); err != nil {
			return err
		}
		if same > 0 {
			return ErrDuplicate
		}
		if total >= maxGuests {
			return ErrTooMany
		}
		var coupleID int64
		if partnerID != 0 {
			var size int
			err := tx.QueryRow(`SELECT p.couple_id, (SELECT count(*) FROM guests g WHERE g.couple_id = p.couple_id AND g.removed = 0)
				FROM guests p WHERE p.id = ? AND p.removed = 0`, partnerID).Scan(&coupleID, &size)
			if errors.Is(err, sql.ErrNoRows) || size >= 2 {
				return ErrCoupleFull
			}
			if err != nil {
				return err
			}
		}
		return insertGuest(tx, name, email, coupleID, false)
	})
}

// RemoveGuest signs a guest out for good. Until scoring closes their scores go
// too; after that the results are final and stay as they are.
func (s *Store) RemoveGuest(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		g, err := oneGuest(tx, `WHERE removed = 0 AND id = ?`, id)
		if err != nil {
			return err
		}
		if g.IsHost {
			return ErrIsHost
		}
		phase, err := setting(tx, "phase")
		if err != nil {
			return err
		}
		stmts := []string{`UPDATE guests SET removed = 1 WHERE id = ?`, `DELETE FROM sessions WHERE guest_id = ?`, `DELETE FROM login_tokens WHERE guest_id = ?`}
		if phase == PhaseBring || phase == PhaseScore {
			stmts = append(stmts, `DELETE FROM scores WHERE guest_id = ?`)
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		if phase == PhaseBring { // nobody left to bring them
			_, err = tx.Exec(`DELETE FROM items WHERE couple_id = ? AND NOT EXISTS (SELECT 1 FROM guests WHERE couple_id = items.couple_id AND removed = 0)`, g.CoupleID)
		}
		return err
	})
}

const itemCols = `SELECT id, couple_id, slot, name, coalesce(number, 0) FROM items `

func scanItem(r *sql.Rows, i *Item) error {
	return r.Scan(&i.ID, &i.CoupleID, &i.Slot, &i.Name, &i.Number)
}

// Items returns the whole table: cheeses, then meats. Before scoring opens
// they're in name order, which gives away nothing about who brought them.
func (s *Store) Items() ([]Item, error) {
	return collect(s.db, scanItem, itemCols+`ORDER BY slot = 3, number, name COLLATE NOCASE`)
}

// ItemByNumber finds an item by the number on the table.
func (s *Store) ItemByNumber(n int) (Item, error) {
	items, err := collect(s.db, scanItem, itemCols+`WHERE number = ?`, n)
	if err == nil && len(items) == 0 {
		err = ErrNoItem
	}
	if err != nil {
		return Item{}, err
	}
	return items[0], nil
}

// SetItems saves what a couple brought. An empty name clears that slot. Guests
// can only do this before scoring opens. The host can also fix a name or add a
// late arrival while scoring is open, but clearing a slot then is RemoveItem's
// job, because it deletes scores.
func (s *Store) SetItems(coupleID int64, names [ItemsPerCouple]string, asHost bool) error {
	return s.tx(func(tx *sql.Tx) error {
		phase, err := setting(tx, "phase")
		if err != nil {
			return err
		}
		if phase != PhaseBring && !(asHost && phase == PhaseScore) {
			return ErrLocked
		}
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM couples WHERE id = ?`, coupleID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrNoItem
		}
		for i, name := range names {
			slot := i + 1
			switch {
			case name == "" && phase == PhaseBring:
				_, err = tx.Exec(`DELETE FROM items WHERE couple_id = ? AND slot = ?`, coupleID, slot)
			case name == "":
				continue
			default:
				_, err = tx.Exec(`INSERT INTO items (couple_id, slot, name, number)
					VALUES (?1, ?2, ?3, CASE WHEN ?4 = 'score' THEN (SELECT coalesce(max(number), 0) + 1 FROM items) END)
					ON CONFLICT (couple_id, slot) DO UPDATE SET name = excluded.name`, coupleID, slot, name, phase)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// RemoveItem takes an item, and any scores for it, off the table.
func (s *Store) RemoveItem(number int) error {
	return s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM items WHERE number = ? AND (SELECT value FROM settings WHERE key = 'phase') = ?`, number, PhaseScore)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNoItem
		}
		return nil
	})
}

const scoreCols = `SELECT guest_id, item_id, appearance, aroma, taste, mouthfeel, note FROM scores `

func scanScore(r *sql.Rows, s *Score) error {
	return r.Scan(&s.GuestID, &s.ItemID, &s.Marks[0], &s.Marks[1], &s.Marks[2], &s.Marks[3], &s.Note)
}

// ScoresBy returns one guest's own scorecards, keyed by item.
func (s *Store) ScoresBy(guestID int64) (map[int64]Score, error) {
	list, err := collect(s.db, scanScore, scoreCols+`WHERE guest_id = ?`, guestID)
	out := map[int64]Score{}
	for _, sc := range list {
		out[sc.ItemID] = sc
	}
	return out, err
}

// ScoreCounts returns how many items each guest has scored, never the scores.
func (s *Store) ScoreCounts() (map[int64]int, error) {
	type row struct {
		id int64
		n  int
	}
	list, err := collect(s.db, func(r *sql.Rows, v *row) error { return r.Scan(&v.id, &v.n) }, `SELECT guest_id, count(*) FROM scores GROUP BY guest_id`)
	out := map[int64]int{}
	for _, r := range list {
		out[r.id] = r.n
	}
	return out, err
}

// SaveScore records a scorecard, replacing the guest's earlier one for that
// item. All the rules are checked in the same transaction as the write.
func (s *Store) SaveScore(guestID int64, number int, marks [4]int, note string) error {
	return s.tx(func(tx *sql.Tx) error {
		phase, err := setting(tx, "phase")
		if err != nil {
			return err
		}
		if phase != PhaseScore {
			return ErrNotOpen
		}
		g, err := oneGuest(tx, `WHERE removed = 0 AND id = ?`, guestID)
		if err != nil {
			return err
		}
		items, err := collect(tx, scanItem, itemCols+`WHERE number = ?`, number)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return ErrNoItem
		}
		if items[0].CoupleID == g.CoupleID {
			return ErrOwnItem
		}
		_, err = tx.Exec(`INSERT INTO scores (guest_id, item_id, appearance, aroma, taste, mouthfeel, note) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (guest_id, item_id) DO UPDATE SET appearance = excluded.appearance, aroma = excluded.aroma,
			taste = excluded.taste, mouthfeel = excluded.mouthfeel, note = excluded.note`,
			g.ID, items[0].ID, marks[0], marks[1], marks[2], marks[3], note)
		return err
	})
}

func movePhase(tx *sql.Tx, from, to string) error {
	res, err := tx.Exec(`UPDATE settings SET value = ? WHERE key = 'phase' AND value = ?`, to, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrPhase
	}
	return nil
}

// OpenScoring locks what people brought and numbers the table in a random
// order, so a number says nothing about who brought it.
func (s *Store) OpenScoring() error {
	return s.tx(func(tx *sql.Tx) error {
		if err := movePhase(tx, PhaseBring, PhaseScore); err != nil {
			return err
		}
		items, err := collect(tx, scanItem, itemCols)
		if err != nil {
			return err
		}
		rand.Shuffle(len(items), func(a, b int) { items[a], items[b] = items[b], items[a] })
		sort.SliceStable(items, func(a, b int) bool { return !items[a].Meat() && items[b].Meat() })
		for i, it := range items {
			if _, err := tx.Exec(`UPDATE items SET number = ? WHERE id = ?`, i+1, it.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// UndoOpen goes back to setting the table, for when scoring was opened by
// mistake. It's refused once anyone has saved a score.
func (s *Store) UndoOpen() error {
	return s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM scores`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrHasScores
		}
		if err := movePhase(tx, PhaseScore, PhaseBring); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE items SET number = NULL`)
		return err
	})
}

// CloseScoring ends scoring for good.
func (s *Store) CloseScoring() error {
	return s.tx(func(tx *sql.Tx) error { return movePhase(tx, PhaseScore, PhaseClosed) })
}

// ShareResults lets every guest see the results.
func (s *Store) ShareResults() error {
	return s.tx(func(tx *sql.Tx) error { return movePhase(tx, PhaseClosed, PhaseShared) })
}

// NewNight clears the table and the scores after a finished night and keeps
// the guest list. Take a backup first.
func (s *Store) NewNight() error {
	return s.tx(func(tx *sql.Tx) error {
		if err := movePhase(tx, PhaseShared, PhaseBring); err != nil {
			return err
		}
		for _, q := range []string{`DELETE FROM scores`, `DELETE FROM items`} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		// A new id makes phones forget half-finished scorecards from last time.
		_, err := tx.Exec(`UPDATE settings SET value = ? WHERE key = 'night'`, newSecret()[:12])
		return err
	})
}

// Backup writes a consistent copy of the database into dir and keeps the
// newest `keep` copies.
func (s *Store) Backup(dir string, now time.Time, keep int) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := filepath.Join(dir, "cheese-"+now.UTC().Format("20060102T150405.000000000")+".db")
	if _, err := s.db.Exec(`VACUUM INTO ?`, name); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return err
	}
	old, err := filepath.Glob(filepath.Join(dir, "cheese-*.db"))
	if err != nil {
		return err
	}
	sort.Strings(old)
	for len(old) > keep {
		if err := os.Remove(old[0]); err != nil {
			return err
		}
		old = old[1:]
	}
	return nil
}

// Changes counts writes since the store opened, to skip needless backups.
func (s *Store) Changes() (n int64, err error) {
	err = s.db.QueryRow(`SELECT total_changes()`).Scan(&n)
	return n, err
}

// coupleNames names each couple after its people, for example "Priya and Tom".
// Someone removed from the list is only named if nobody else is left.
func coupleNames(q querier) (map[int64]string, error) {
	type row struct {
		couple  int64
		name    string
		removed bool
	}
	rows, err := collect(q, func(r *sql.Rows, v *row) error { return r.Scan(&v.couple, &v.name, &v.removed) },
		`SELECT couple_id, name, removed FROM guests ORDER BY removed, id`)
	if err != nil {
		return nil, err
	}
	names, gone := map[int64][]string{}, map[int64][]string{}
	for _, r := range rows {
		if r.removed {
			gone[r.couple] = append(gone[r.couple], r.name)
		} else {
			names[r.couple] = append(names[r.couple], r.name)
		}
	}
	out := map[int64]string{}
	for id, n := range gone {
		out[id] = strings.Join(n[:min(len(n), 2)], " and ")
	}
	for id, n := range names {
		out[id] = strings.Join(n, " and ")
	}
	return out, nil
}
