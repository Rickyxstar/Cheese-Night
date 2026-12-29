// Package app is Cheese Night: guests score what everyone brought, and the host
// reveals the results.
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

func itoa(n int) string { return strconv.Itoa(n) }

// assetVersion changes whenever a static file does, so phones never mix old
// and new ones.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(staticFiles, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFiles.ReadFile(p)
			h.Write(b)
		}
		return err
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"asset": func(name string) string { return "/static/" + name + "?v=" + assetVersion },
	"rat":   func(r *big.Rat) string { return r.FloatString(2) },
	"pct": func(n, of int) string {
		if of == 0 {
			return "0%"
		}
		return itoa(n*100/of) + "%"
	},
	"tint": func(n int) string {
		if n == 0 {
			return "t0"
		}
		return "t" + itoa((n-1)%12+1)
	},
	"marks": func() []int { return []int{1, 2, 3, 4, 5} },
	"rows":  func(phase string, rows []tableRow) any { return map[string]any{"Phase": phase, "Rows": rows} },
}).ParseFS(templateFiles, "templates/*.html"))

// Config is everything the app needs to run.
type Config struct {
	Store     *Store
	Mailer    Mailer
	BaseURL   string // for example https://cheese.example.com:8443
	BackupDir string
	Now       func() time.Time // for tests; defaults to time.Now
}

// App serves the site.
type App struct {
	Config
	secure  bool
	handler http.Handler
	sending sync.WaitGroup
}

// New checks the configuration and builds the site.
func New(c Config) (*App, error) {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || strings.Trim(u.Path, "/") != "" {
		return nil, fmt.Errorf("BASE_URL %q must look like https://cheese.example.com", c.BaseURL)
	}
	c.BaseURL = u.Scheme + "://" + u.Host
	if c.Now == nil {
		c.Now = time.Now
	}
	a := &App{Config: c, secure: u.Scheme == "https"}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /static/{file}", static)
	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) { // at the root, so it covers every page
		http.ServeFileFS(w, r, staticFiles, "static/sw.js")
	})
	mux.HandleFunc("GET /{$}", a.home)
	mux.HandleFunc("POST /login", a.login)
	mux.HandleFunc("GET /code", a.codePage)
	mux.HandleFunc("POST /code", a.useCode)
	mux.HandleFunc("GET /in", a.linkPage)
	mux.HandleFunc("POST /in", a.useLink)
	mux.HandleFunc("POST /logout", a.logout)

	mux.HandleFunc("GET /state", a.guest(a.state))
	mux.HandleFunc("GET /mine", a.guest(a.minePage))
	mux.HandleFunc("POST /mine", a.guest(a.saveMine))
	mux.HandleFunc("GET /items/{number}", a.guest(a.scorePage))
	mux.HandleFunc("POST /items/{number}", a.guest(a.saveScore))

	mux.HandleFunc("GET /reveal", a.host(a.reveal))
	mux.HandleFunc("GET /host", a.host(a.hostPage))
	mux.HandleFunc("GET /host/qr", a.host(a.joinQR))
	mux.HandleFunc("POST /host/guests", a.host(a.addGuest))
	mux.HandleFunc("GET /host/guests/{id}/remove", a.host(a.confirmRemoveGuest))
	mux.HandleFunc("POST /host/guests/{id}/remove", a.host(a.removeGuest))
	mux.HandleFunc("POST /host/guests/{id}/link", a.host(a.guestQR))
	mux.HandleFunc("GET /host/items", a.host(a.hostItems))
	mux.HandleFunc("POST /host/items", a.host(a.saveHostItems))
	mux.HandleFunc("GET /host/items/{number}/remove", a.host(a.confirmRemoveItem))
	mux.HandleFunc("POST /host/items/{number}/remove", a.host(a.removeItem))
	mux.HandleFunc("GET /host/phase/{action}", a.host(a.confirmPhase))
	mux.HandleFunc("POST /host/phase/{action}", a.host(a.changePhase))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { a.notFound(w) })

	// Browsers may only change things from the app's own pages.
	cross := http.NewCrossOriginProtection()
	if err := cross.AddTrustedOrigin(c.BaseURL); err != nil {
		return nil, err
	}
	a.handler = a.protect(cross.Handler(mux))
	return a, nil
}

// ServeHTTP makes App an http.Handler.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.handler.ServeHTTP(w, r) }

// Wait blocks until every sign-in email in progress has been sent.
func (a *App) Wait() { a.sending.Wait() }

func (a *App) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; worker-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex")
		h.Set("Cache-Control", "no-store")
		if a.secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		defer func() {
			if e := recover(); e != nil {
				slog.Error("panic", "path", r.URL.Path, "error", e)
				a.message(w, r, http.StatusInternalServerError, "Something went wrong. Try again in a moment.")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := a.Store.Ping(ctx); err != nil {
		slog.Error("health check", "error", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

func static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	b, err := staticFiles.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}

// page is what every template gets.
type page struct {
	Title string
	Guest *Guest // nil when signed out
	Phase string
	Night string
	Tab   string // which tab is lit; none are shown if empty
	Live  string // "all" reloads on any change, "phase" when the night moves on
	V     string // the state this page was drawn from
	Error string
	Data  any
}

func (a *App) render(w http.ResponseWriter, status int, name string, p page) {
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, name, p); err != nil {
		slog.Error("render", "template", name, "error", err)
		http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	b.WriteTo(w)
}

func wantsJSON(r *http.Request) bool { return r.Header.Get("Accept") == "application/json" }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (a *App) message(w http.ResponseWriter, r *http.Request, status int, text string) {
	if wantsJSON(r) {
		writeJSON(w, status, map[string]string{"error": text})
		return
	}
	a.render(w, status, "message", page{Title: "Cheese Night", Data: text})
}

func (a *App) notFound(w http.ResponseWriter) {
	a.render(w, http.StatusNotFound, "message", page{Title: "Not found", Data: "There's nothing here."})
}

// statusFor maps an error a guest may see to a status; ok is false for faults.
func statusFor(err error) (status int, ok bool) {
	switch {
	case errors.Is(err, ErrOwnItem), errors.Is(err, ErrIsHost):
		return http.StatusForbidden, true
	case errors.Is(err, ErrNoItem), errors.Is(err, sql.ErrNoRows):
		return http.StatusNotFound, true
	case errors.Is(err, ErrNotOpen), errors.Is(err, ErrLocked), errors.Is(err, ErrPhase), errors.Is(err, ErrDuplicate),
		errors.Is(err, ErrCoupleFull), errors.Is(err, ErrTooMany), errors.Is(err, ErrHasScores):
		return http.StatusConflict, true
	}
	return http.StatusInternalServerError, false
}

func (a *App) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, ok := statusFor(err)
	text := err.Error()
	if errors.Is(err, sql.ErrNoRows) {
		text = "That's not here any more."
	}
	if !ok {
		slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		text = "Something went wrong. Try again in a moment."
	}
	a.message(w, r, status, text)
}

// Cookies. The __Host- prefix makes browsers insist on HTTPS and stops other
// rickyxstar.com sites from setting them.
func (a *App) cookieName(name string) string {
	if a.secure {
		return "__Host-" + name
	}
	return name
}

func (a *App) setCookie(w http.ResponseWriter, name, value string, life time.Duration) {
	c := &http.Cookie{Name: a.cookieName(name), Value: value, Path: "/", MaxAge: int(life.Seconds()), HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteLaxMode}
	if value == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (a *App) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(a.cookieName(name))
	if err != nil || len(c.Value) != 43 { // the length of newSecret
		return ""
	}
	return c.Value
}

type guestHandler func(http.ResponseWriter, *http.Request, Guest)

func (a *App) whoIs(r *http.Request) (Guest, error) {
	id := a.cookie(r, "session")
	if id == "" {
		return Guest{}, sql.ErrNoRows
	}
	return a.Store.SessionGuest(id, a.Now())
}

// guest lets signed-in guests through and sends everyone else to sign in.
func (a *App) guest(next guestHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, err := a.whoIs(r)
		switch {
		case errors.Is(err, sql.ErrNoRows) && wantsJSON(r):
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "You're signed out. Sign in again to carry on."})
		case errors.Is(err, sql.ErrNoRows):
			http.Redirect(w, r, "/", http.StatusSeeOther)
		case err != nil:
			a.fail(w, r, err)
		default:
			next(w, r, g)
		}
	}
}

// host lets only the host through. Everyone else, signed in or not, is told
// the page doesn't exist.
func (a *App) host(next guestHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, err := a.whoIs(r)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			a.fail(w, r, err)
			return
		}
		if err != nil || !g.IsHost {
			a.notFound(w)
			return
		}
		next(w, r, g)
	}
}

// canSeeResults is the one rule for who may see results, and when.
func canSeeResults(g Guest, phase string) bool {
	return phase == PhaseShared || (phase == PhaseClosed && g.IsHost)
}

// stateOf sums up what a live page depends on. Guests' versions never include
// how far others have got, or anything about results.
func (a *App) stateOf(g Guest) (phase, night, v string, err error) {
	if phase, err = a.Store.Phase(); err != nil {
		return
	}
	if night, err = setting(a.Store.db, "night"); err != nil {
		return
	}
	items, err := a.Store.Items()
	if err != nil {
		return
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "%d %q\n", it.Number, it.Name)
	}
	if g.IsHost {
		var gs []Guest
		var counts map[int64]int
		if gs, err = a.Store.Guests(); err != nil {
			return
		}
		if counts, err = a.Store.ScoreCounts(); err != nil {
			return
		}
		for _, x := range gs {
			fmt.Fprintln(&b, x.ID, counts[x.ID], x.MailStatus)
		}
	}
	return phase, night, hash(b.String())[:16], nil
}

func (a *App) state(w http.ResponseWriter, r *http.Request, g Guest) {
	phase, night, v, err := a.stateOf(g)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"phase": phase + "/" + night, "v": v})
}

func (a *App) show(w http.ResponseWriter, r *http.Request, g Guest, status int, name string, p page) {
	phase, night, v, err := a.stateOf(g)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	p.Guest, p.Phase, p.Night, p.V = &g, phase, night, v
	a.render(w, status, name, p)
}

// Signing in

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	email, err := cleanEmail(r.PostFormValue("email"))
	if err != nil {
		a.render(w, http.StatusBadRequest, "login", page{Title: "Cheese Night", Error: err.Error(), Data: r.PostFormValue("email")})
		return
	}
	// Keep the browser's secret if it has one, so a double tap doesn't stop
	// the code in the first email from working.
	browser := a.cookie(r, "ask")
	if browser == "" {
		browser = newSecret()
	}
	a.setCookie(w, "ask", browser, linkLife)
	// The lookup happens after the reply, so neither the answer nor how long
	// it takes says whether this email is on the list.
	a.sending.Go(func() { a.sendSignIn(email, browser) })
	http.Redirect(w, r, "/code", http.StatusSeeOther)
}

func (a *App) sendSignIn(email, browser string) {
	g, err := a.Store.GuestByEmail(email)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	var token, code string
	if err == nil {
		token, code, err = a.Store.CreateLogin(g.ID, browser, a.Now(), true)
	}
	if errors.Is(err, errSlowDown) {
		slog.Warn("sign-in email held back: too many requests", "guest", g.ID)
		return
	}
	status := "sent"
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = a.Mailer.SendSignIn(ctx, g.Email, g.Name, a.BaseURL+"/in?t="+token, code)
	}
	if err != nil {
		status = "failed"
		slog.Error("sign-in email failed", "guest", g.ID, "error", err)
	}
	if g.ID != 0 {
		if err := a.Store.SetMailStatus(g.ID, status); err != nil {
			slog.Error("save mail status", "error", err)
		}
	}
}

func (a *App) codePage(w http.ResponseWriter, r *http.Request) {
	if _, err := a.whoIs(r); err == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	a.render(w, http.StatusOK, "code", page{Title: "Check your email"})
}

func (a *App) useCode(w http.ResponseWriter, r *http.Request) {
	code := strings.Map(func(c rune) rune {
		if c == ' ' || c == '-' {
			return -1
		}
		return c
	}, r.PostFormValue("code"))
	session, err := a.Store.UseCode(a.cookie(r, "ask"), code, a.Now())
	if errors.Is(err, ErrBadSignIn) {
		a.render(w, http.StatusForbidden, "code", page{Title: "Check your email", Error: err.Error()})
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.signedIn(w, r, session)
}

func (a *App) linkPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("t")
	g, err := a.Store.PeekLink(token, a.Now())
	if errors.Is(err, ErrBadSignIn) {
		if _, err := a.whoIs(r); err == nil { // tapped the same link again
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		a.message(w, r, http.StatusForbidden, ErrBadSignIn.Error())
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, http.StatusOK, "link", page{Title: "Sign in", Data: map[string]string{"Token": token, "Name": g.Name}})
}

func (a *App) useLink(w http.ResponseWriter, r *http.Request) {
	session, err := a.Store.UseLink(r.PostFormValue("t"), a.Now())
	if errors.Is(err, ErrBadSignIn) {
		a.message(w, r, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.signedIn(w, r, session)
}

func (a *App) signedIn(w http.ResponseWriter, r *http.Request, session string) {
	if old := a.cookie(r, "session"); old != "" {
		if err := a.Store.EndSession(old); err != nil {
			slog.Error("end old session", "error", err)
		}
	}
	a.setCookie(w, "session", session, sessionLife)
	a.setCookie(w, "ask", "", 0)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if id := a.cookie(r, "session"); id != "" {
		if err := a.Store.EndSession(id); err != nil {
			a.fail(w, r, err)
			return
		}
	}
	a.setCookie(w, "session", "", 0)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// The table

type tableRow struct {
	Item
	Own    bool
	Scored bool
	Mine   string // the guest's own average
}

type tableData struct {
	Cheeses, Meats []tableRow
	Done, Total    int
	Missing        int // things this couple hasn't named yet
}

func (d tableData) Left() int { return d.Total - d.Done }

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	g, err := a.whoIs(r)
	if errors.Is(err, sql.ErrNoRows) {
		a.render(w, http.StatusOK, "login", page{Title: "Cheese Night"})
		return
	}
	var phase string
	if err == nil {
		phase, err = a.Store.Phase()
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	switch {
	case phase == PhaseShared:
		a.results(w, r, g)
	case phase == PhaseClosed && !g.IsHost:
		a.show(w, r, g, http.StatusOK, "wait", page{Title: "Eyes on the TV", Live: "all"})
	default:
		a.table(w, r, g)
	}
}

func (a *App) table(w http.ResponseWriter, r *http.Request, g Guest) {
	items, err := a.Store.Items()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	mine, err := a.Store.ScoresBy(g.ID)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := tableData{Missing: ItemsPerCouple}
	for _, it := range items {
		row := tableRow{Item: it, Own: it.CoupleID == g.CoupleID}
		if sc, ok := mine[it.ID]; ok {
			row.Scored, row.Mine = true, sc.Average()
			d.Done++
		}
		if row.Own {
			d.Missing--
		} else {
			d.Total++
		}
		if it.Meat() {
			d.Meats = append(d.Meats, row)
		} else {
			d.Cheeses = append(d.Cheeses, row)
		}
	}
	a.show(w, r, g, http.StatusOK, "table", page{Title: "The table", Tab: "table", Live: "all", Data: d})
}

func (a *App) results(w http.ResponseWriter, r *http.Request, g Guest) {
	phase, err := a.Store.Phase()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !canSeeResults(g, phase) {
		a.notFound(w)
		return
	}
	res, err := a.Store.Results()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.show(w, r, g, http.StatusOK, "results", page{Title: "Final scores", Tab: "table", Live: "phase", Data: res})
}

// What you brought

type slot struct {
	Slot, Number int
	Label, Name  string
}

var slotLabels = [ItemsPerCouple]string{"First cheese", "Second cheese", "Meat"}

func slotsFor(items []Item, coupleID int64) []slot {
	out := make([]slot, ItemsPerCouple)
	for i := range out {
		out[i] = slot{Slot: i + 1, Label: slotLabels[i]}
	}
	for _, it := range items {
		if it.CoupleID == coupleID {
			out[it.Slot-1].Name, out[it.Slot-1].Number = it.Name, it.Number
		}
	}
	return out
}

func readSlots(r *http.Request) (names [ItemsPerCouple]string, err error) {
	for i := range names {
		var e error
		if names[i], e = cleanText(r.PostFormValue("item"+itoa(i+1)), maxItemName); e != nil && err == nil {
			err = fmt.Errorf("%s: %w", slotLabels[i], e)
		}
	}
	return names, err
}

func (a *App) minePage(w http.ResponseWriter, r *http.Request, g Guest) {
	phase, err := a.Store.Phase()
	if err == nil && phase == PhaseClosed && !g.IsHost {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	var items []Item
	if err == nil {
		items, err = a.Store.Items()
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.show(w, r, g, http.StatusOK, "mine", page{Title: "What you brought", Tab: "mine", Live: "phase", Data: slotsFor(items, g.CoupleID)})
}

func (a *App) saveMine(w http.ResponseWriter, r *http.Request, g Guest) {
	names, err := readSlots(r)
	if err != nil {
		typed := slotsFor(nil, 0)
		for i := range typed {
			typed[i].Name = r.PostFormValue("item" + itoa(i+1))
		}
		a.show(w, r, g, http.StatusBadRequest, "mine", page{Title: "What you brought", Tab: "mine", Error: err.Error(), Data: typed})
		return
	}
	if err := a.Store.SetItems(g.CoupleID, names, false); err != nil {
		a.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// Scoring

type scoreData struct {
	Item  Item
	Score Score
	Saved bool
}

// Category pairs a label with its form field and saved mark.
type Category struct {
	Label, Field string
	Mark         int
}

// Categories lists the four rows of the scorecard.
func (d scoreData) Categories() []Category {
	out := make([]Category, len(Categories))
	for i, c := range Categories {
		out[i] = Category{c, strings.ToLower(c), d.Score.Marks[i]}
	}
	return out
}

func numberFrom(r *http.Request) int {
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || n < 1 {
		return -1 // matches nothing
	}
	return n
}

func (a *App) scorePage(w http.ResponseWriter, r *http.Request, g Guest) {
	phase, err := a.Store.Phase()
	if err == nil && phase != PhaseScore {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	var it Item
	if err == nil {
		it, err = a.Store.ItemByNumber(numberFrom(r))
	}
	if err == nil && it.CoupleID == g.CoupleID {
		err = ErrOwnItem
	}
	var mine map[int64]Score
	if err == nil {
		mine, err = a.Store.ScoresBy(g.ID)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	sc, saved := mine[it.ID]
	a.show(w, r, g, http.StatusOK, "score", page{Title: it.Name, Live: "phase", Data: scoreData{it, sc, saved}})
}

func (a *App) saveScore(w http.ResponseWriter, r *http.Request, g Guest) {
	if err := r.ParseForm(); err != nil {
		a.message(w, r, http.StatusBadRequest, "That was too much to save.")
		return
	}
	var marks [4]int
	for i, c := range Categories {
		v := r.PostForm[strings.ToLower(c)]
		// Exactly one digit from 1 to 5: no 4.5, +4, 04 or second answers.
		if len(v) != 1 || len(v[0]) != 1 || v[0][0] < '1' || v[0][0] > '5' {
			a.message(w, r, http.StatusBadRequest, "Rate all four from 1 to 5, then save.")
			return
		}
		marks[i] = int(v[0][0] - '0')
	}
	note, err := cleanText(r.PostForm.Get("note"), maxNote)
	if err != nil {
		a.message(w, r, http.StatusBadRequest, "Note: "+err.Error())
		return
	}
	if err := a.Store.SaveScore(g.ID, numberFrom(r), marks, note); err != nil {
		a.fail(w, r, err)
		return
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]bool{"saved": true})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// The host

type hostGuest struct {
	Guest
	Couple      string
	Done, Total int
}

type hostData struct {
	Guests   []hostGuest
	Partners []Guest // people who could still be given a partner
	Missing  []string
	Waiting  int
	Scores   int
	Name     string // what was typed, if it has to be fixed
	Email    string
}

func (a *App) hostData() (hostData, error) {
	var d hostData
	guests, err := a.Store.Guests()
	if err != nil {
		return d, err
	}
	items, err := a.Store.Items()
	if err != nil {
		return d, err
	}
	counts, err := a.Store.ScoreCounts()
	if err != nil {
		return d, err
	}
	names, err := coupleNames(a.Store.db)
	if err != nil {
		return d, err
	}
	brought, size := map[int64]int{}, map[int64]int{}
	for _, it := range items {
		brought[it.CoupleID]++
	}
	for _, g := range guests {
		size[g.CoupleID]++
	}
	seen := map[int64]bool{}
	for _, g := range guests {
		hg := hostGuest{Guest: g, Couple: names[g.CoupleID], Done: counts[g.ID], Total: len(items) - brought[g.CoupleID]}
		d.Guests = append(d.Guests, hg)
		d.Scores += hg.Done
		if hg.Done < hg.Total {
			d.Waiting++
		}
		if size[g.CoupleID] == 1 {
			d.Partners = append(d.Partners, g)
		}
		if n := ItemsPerCouple - brought[g.CoupleID]; n > 0 && !seen[g.CoupleID] {
			seen[g.CoupleID] = true
			d.Missing = append(d.Missing, fmt.Sprintf("%s (%d missing)", names[g.CoupleID], n))
		}
	}
	return d, nil
}

func (a *App) hostPage(w http.ResponseWriter, r *http.Request, g Guest) {
	a.showHost(w, r, g, http.StatusOK, "", "", "")
}

func (a *App) showHost(w http.ResponseWriter, r *http.Request, g Guest, status int, problem, name, email string) {
	d, err := a.hostData()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d.Name, d.Email = name, email
	a.show(w, r, g, status, "host", page{Title: "Host", Tab: "host", Live: "all", Error: problem, Data: d})
}

func (a *App) addGuest(w http.ResponseWriter, r *http.Request, g Guest) {
	rawName, rawEmail := r.PostFormValue("name"), r.PostFormValue("email")
	name, err := cleanText(rawName, maxPersonName)
	if err == nil && name == "" {
		err = errors.New("Add a name so everyone knows who they are.")
	}
	var email string
	if err == nil {
		email, err = cleanEmail(rawEmail)
	}
	var partner int64
	if p := r.PostFormValue("partner"); err == nil && p != "" {
		if partner, err = strconv.ParseInt(p, 10, 64); err != nil || partner < 1 {
			err = ErrCoupleFull
		}
	}
	if err != nil {
		a.showHost(w, r, g, http.StatusBadRequest, err.Error(), rawName, rawEmail)
		return
	}
	if err := a.Store.AddGuest(name, email, partner); err != nil {
		if status, ok := statusFor(err); ok {
			a.showHost(w, r, g, status, err.Error(), rawName, rawEmail)
			return
		}
		a.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/host", http.StatusSeeOther)
}

func (a *App) target(r *http.Request) (Guest, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return Guest{}, sql.ErrNoRows
	}
	return a.Store.GuestByID(id)
}

// confirmation asks the host before anything that can't be undone.
type confirmation struct {
	Title, Text, Action, Button, Back string
	List                              []string
	Type                              string // what must be typed to go ahead
}

func (a *App) confirm(w http.ResponseWriter, r *http.Request, g Guest, status int, problem string, c confirmation) {
	a.show(w, r, g, status, "confirm", page{Title: c.Title, Error: problem, Data: c})
}

func (a *App) confirmRemoveGuest(w http.ResponseWriter, r *http.Request, g Guest) {
	t, err := a.target(r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	phase, err := a.Store.Phase()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	text := "They'll be signed out straight away and their scores will be deleted."
	if phase == PhaseClosed || phase == PhaseShared {
		text = "They'll be signed out straight away. Their scores still count, because scoring has closed."
	}
	a.confirm(w, r, g, http.StatusOK, "", confirmation{Title: "Remove " + t.Name + "?", Text: text, Action: r.URL.Path, Button: "Yes, remove " + t.Name, Back: "/host"})
}

func (a *App) removeGuest(w http.ResponseWriter, r *http.Request, _ Guest) {
	t, err := a.target(r)
	if err == nil {
		err = a.Store.RemoveGuest(t.ID)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/host", http.StatusSeeOther)
}

type qrData struct {
	Heading, Text, Path, URL string
	Size                     int
}

// qrFor draws a QR code as one SVG path, with the quiet border scanners need.
func qrFor(heading, text, link string) (qrData, error) {
	c, err := qr.Encode(link, qr.M)
	if err != nil {
		return qrData{}, err
	}
	var b strings.Builder
	for y := range c.Size {
		for x := range c.Size {
			if c.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	return qrData{heading, text, b.String(), link, c.Size + 8}, nil
}

func (a *App) showQR(w http.ResponseWriter, r *http.Request, g Guest, d qrData, err error) {
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.show(w, r, g, http.StatusOK, "qr", page{Title: d.Heading, Data: d})
}

func (a *App) joinQR(w http.ResponseWriter, r *http.Request, g Guest) {
	d, err := qrFor("Scan to join", "Then enter the email your host has for you.", a.BaseURL)
	a.showQR(w, r, g, d, err)
}

// guestQR signs a guest in without email, for when theirs doesn't arrive.
func (a *App) guestQR(w http.ResponseWriter, r *http.Request, g Guest) {
	t, err := a.target(r)
	var token string
	if err == nil {
		token, _, err = a.Store.CreateLogin(t.ID, newSecret(), a.Now(), false)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d, err := qrFor("Sign in "+t.Name, "Only "+t.Name+" should scan this. It works once, for 15 minutes.", a.BaseURL+"/in?t="+token)
	d.URL = ""
	a.showQR(w, r, g, d, err)
}

type hostCouple struct {
	ID    int64
	Name  string
	Slots []slot
}

func (a *App) hostItems(w http.ResponseWriter, r *http.Request, g Guest) {
	a.showHostItems(w, r, g, http.StatusOK, "")
}

func (a *App) showHostItems(w http.ResponseWriter, r *http.Request, g Guest, status int, problem string) {
	items, err := a.Store.Items()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	guests, err := a.Store.Guests()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	names, err := coupleNames(a.Store.db)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	var out []hostCouple
	seen := map[int64]bool{}
	add := func(id int64) {
		if !seen[id] {
			seen[id] = true
			out = append(out, hostCouple{id, names[id], slotsFor(items, id)})
		}
	}
	for _, x := range guests {
		add(x.CoupleID)
	}
	for _, it := range items { // left behind by people since removed
		add(it.CoupleID)
	}
	a.show(w, r, g, status, "hostitems", page{Title: "What everyone brought", Error: problem, Data: out})
}

func (a *App) saveHostItems(w http.ResponseWriter, r *http.Request, g Guest) {
	id, err := strconv.ParseInt(r.PostFormValue("couple"), 10, 64)
	if err != nil {
		a.fail(w, r, ErrNoItem)
		return
	}
	names, err := readSlots(r)
	if err != nil {
		a.showHostItems(w, r, g, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.Store.SetItems(id, names, true); err != nil {
		a.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/items", http.StatusSeeOther)
}

func (a *App) confirmRemoveItem(w http.ResponseWriter, r *http.Request, g Guest) {
	it, err := a.Store.ItemByNumber(numberFrom(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.confirm(w, r, g, http.StatusOK, "", confirmation{Title: "Take " + it.Name + " off the table?", Text: "Any scores for it will be deleted.", Action: r.URL.Path, Button: "Yes, take it off", Back: "/host/items"})
}

func (a *App) removeItem(w http.ResponseWriter, r *http.Request, _ Guest) {
	if err := a.Store.RemoveItem(numberFrom(r)); err != nil {
		a.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/host/items", http.StatusSeeOther)
}

const newNightWords = "new night"

func (a *App) phaseConfirmation(action string) (confirmation, bool, error) {
	d, err := a.hostData()
	c := confirmation{Action: "/host/phase/" + action, Back: "/host"}
	switch action {
	case "open":
		c.Title, c.Text, c.Button = "Open the scoring?", "This locks what everyone brought and puts it on the table.", "Yes, open scoring"
		if len(d.Missing) > 0 {
			c.Text = "Some couples haven't named everything they're bringing. You can add late arrivals yourself after scoring opens."
			c.List = d.Missing
		}
	case "undo":
		c.Title, c.Text, c.Button = "Go back to setting the table?", "Couples will be able to change what they brought again.", "Yes, go back"
	case "close":
		c.Title, c.Text, c.Button = "Close it now?", "Everyone has finished. Closing is final, so nobody can change a score after this.", "Yes, close scoring"
		if d.Waiting > 0 {
			who := itoa(d.Waiting) + " people haven't"
			if d.Waiting == 1 {
				who = "1 person hasn't"
			}
			c.Text = who + " finished. Closing is final, and anything they left blank won't count."
		}
	case "new":
		c.Title, c.Text, c.Button = "Start a new night?", "This clears the cheeses, meats and scores, and keeps the guest list. A backup is saved first.", "Clear it and start again"
		c.Type = newNightWords
	default:
		return c, false, err
	}
	return c, true, err
}

func (a *App) confirmPhase(w http.ResponseWriter, r *http.Request, g Guest) {
	c, ok, err := a.phaseConfirmation(r.PathValue("action"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !ok {
		a.notFound(w)
		return
	}
	a.confirm(w, r, g, http.StatusOK, "", c)
}

func (a *App) changePhase(w http.ResponseWriter, r *http.Request, g Guest) {
	next := "/host"
	var err error
	switch r.PathValue("action") {
	case "open":
		err = a.Store.OpenScoring()
	case "undo":
		err = a.Store.UndoOpen()
	case "close":
		err, next = a.Store.CloseScoring(), "/reveal"
	case "share":
		err, next = a.Store.ShareResults(), "/"
	case "new":
		if strings.ToLower(strings.TrimSpace(r.PostFormValue("typed"))) != newNightWords {
			c, _, err := a.phaseConfirmation("new")
			if err != nil {
				a.fail(w, r, err)
				return
			}
			a.confirm(w, r, g, http.StatusBadRequest, "Type "+newNightWords+" to go ahead.", c)
			return
		}
		if err = a.Backup(); err == nil {
			err = a.Store.NewNight()
		}
	default:
		a.notFound(w)
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	slog.Info("phase changed", "action", r.PathValue("action"))
	http.Redirect(w, r, next, http.StatusSeeOther)
}

type revealData struct {
	Slide
	Step    int
	Prev    int
	Next    int // 0 on the last slide
	NextTxt string
}

func (a *App) reveal(w http.ResponseWriter, r *http.Request, g Guest) {
	phase, err := a.Store.Phase()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if !canSeeResults(g, phase) {
		http.Redirect(w, r, "/host", http.StatusSeeOther)
		return
	}
	res, err := a.Store.Results()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	slides := res.Slides()
	step, err := strconv.Atoi(r.URL.Query().Get("step"))
	if err != nil {
		step = 0
	}
	step = max(0, min(step, len(slides)-1))
	d := revealData{Slide: slides[step], Step: step, Prev: step - 1}
	if step+1 < len(slides) {
		d.Next, d.NextTxt = step+1, slides[step+1].Next
	}
	a.show(w, r, g, http.StatusOK, "reveal", page{Title: "The reveal", Data: d})
}

// Backup saves a copy of the database now.
func (a *App) Backup() error {
	if a.BackupDir == "" {
		return nil
	}
	return a.Store.Backup(a.BackupDir, a.Now(), 48)
}
