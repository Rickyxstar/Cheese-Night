package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type sentMail struct{ to, link, code string }

type fakeMailer struct {
	mu   sync.Mutex
	sent []sentMail
	err  error
}

func (m *fakeMailer) SendSignIn(_ context.Context, to, _, link, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.sent = append(m.sent, sentMail{to, link, code})
	return nil
}

// night is a running app with the guest list the real night has.
type night struct {
	t      *testing.T
	app    *App
	store  *Store
	mail   *fakeMailer
	srv    *httptest.Server
	now    time.Time
	people map[string]*phone
}

var couples = [][2]string{{"Ricky", "Sam"}, {"Priya", "Tom"}, {"Jo", "Alex"}, {"Mina", "Lee"}}

func newNight(t *testing.T) *night {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "test.db"))
	must(t, err)
	n := &night{t: t, store: store, mail: &fakeMailer{}, now: time.Date(2027, 1, 16, 19, 0, 0, 0, time.UTC), people: map[string]*phone{}}
	must(t, store.EnsureHost("Ricky", "ricky@example.com"))
	n.srv = httptest.NewUnstartedServer(nil)
	n.app, err = New(Config{Store: store, Mailer: n.mail, BaseURL: "http://" + n.srv.Listener.Addr().String(), BackupDir: filepath.Join(dir, "backups"), Now: func() time.Time { return n.now }})
	must(t, err)
	n.srv.Config.Handler = n.app
	n.srv.Start()
	t.Cleanup(func() { n.srv.Close(); n.app.Wait(); store.Close() })
	for i, c := range couples {
		for j, name := range c {
			email := strings.ToLower(name) + "@example.com"
			if i+j > 0 {
				var partner int64
				if j == 1 {
					g, err := store.GuestByEmail(strings.ToLower(c[0]) + "@example.com")
					must(t, err)
					partner = g.ID
				}
				must(t, store.AddGuest(name, email, partner))
			}
			g, err := store.GuestByEmail(email)
			must(t, err)
			token, _, err := store.CreateLogin(g.ID, newSecret(), n.now, false)
			must(t, err)
			p := n.phone()
			p.guest = g
			p.post("/in", "t", token).want(http.StatusOK)
			n.people[name] = p
		}
	}
	return n
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// brought fills the table: "Priya 1" is Priya and Tom's first cheese.
func (n *night) brought() {
	n.t.Helper()
	for _, c := range couples {
		n.people[c[0]].post("/mine", "item1", c[0]+" 1", "item2", c[0]+" 2", "item3", c[0]+" 3").want(http.StatusOK)
	}
}

func (n *night) open() {
	n.t.Helper()
	n.brought()
	n.people["Ricky"].post("/host/phase/open").want(http.StatusOK)
}

func (n *night) number(name string) int {
	n.t.Helper()
	items, err := n.store.Items()
	must(n.t, err)
	for _, it := range items {
		if it.Name == name {
			return it.Number
		}
	}
	n.t.Fatalf("no item called %q", name)
	return 0
}

type phone struct {
	n     *night
	c     *http.Client
	guest Guest
}

func (n *night) phone() *phone {
	jar, _ := cookiejar.New(nil)
	return &phone{n: n, c: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

type answer struct {
	t      *testing.T
	what   string
	status int
	body   string
	path   string
	header http.Header
}

func (a answer) want(status int) answer {
	a.t.Helper()
	if a.status != status {
		a.t.Fatalf("%s: got %d, want %d\n%s", a.what, a.status, status, a.body)
	}
	return a
}

func (a answer) has(parts ...string) answer {
	a.t.Helper()
	for _, p := range parts {
		if !strings.Contains(a.body, p) {
			a.t.Fatalf("%s: missing %q in\n%s", a.what, p, a.body)
		}
	}
	return a
}

func (a answer) hasNot(parts ...string) answer {
	a.t.Helper()
	for _, p := range parts {
		if strings.Contains(a.body, p) {
			a.t.Fatalf("%s: should not contain %q in\n%s", a.what, p, a.body)
		}
	}
	return a
}

func (p *phone) do(req *http.Request) answer {
	p.n.t.Helper()
	res, err := p.c.Do(req)
	must(p.n.t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(p.n.t, err)
	return answer{p.n.t, req.Method + " " + req.URL.Path, res.StatusCode, string(b), res.Request.URL.Path, res.Header}
}

func (p *phone) request(method, path, body string) *http.Request {
	p.n.t.Helper()
	req, err := http.NewRequest(method, p.n.srv.URL+path, strings.NewReader(body))
	must(p.n.t, err)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req
}

func (p *phone) get(path string) answer {
	p.n.t.Helper()
	return p.do(p.request(http.MethodGet, path, ""))
}

func form(kv ...string) string {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v.Encode()
}

func (p *phone) post(path string, kv ...string) answer {
	p.n.t.Helper()
	return p.do(p.request(http.MethodPost, path, form(kv...)))
}

func (p *phone) score(number int, a, r, t, m string) answer {
	p.n.t.Helper()
	return p.post(fmt.Sprintf("/items/%d", number), "appearance", a, "aroma", r, "taste", t, "mouthfeel", m)
}

func (n *night) scoreCount() int {
	n.t.Helper()
	var c int
	must(n.t, n.store.db.QueryRow(`SELECT count(*) FROM scores`).Scan(&c))
	return c
}

// Signing in

func (n *night) askFor(p *phone, email string) answer {
	n.t.Helper()
	a := p.post("/login", "email", email).want(http.StatusOK)
	n.app.Wait()
	return a
}

func (n *night) lastMail() sentMail {
	n.t.Helper()
	if len(n.mail.sent) == 0 {
		n.t.Fatal("no email was sent")
	}
	return n.mail.sent[len(n.mail.sent)-1]
}

func tokenIn(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	must(t, err)
	return u.Query().Get("t")
}

func TestStrangersLearnNothing(t *testing.T) {
	n := newNight(t)
	known, unknown := n.phone(), n.phone()
	a := n.askFor(known, " PRIYA@Example.com ")
	b := n.askFor(unknown, "stranger@example.com")
	if a.body != b.body || a.path != b.path {
		t.Fatal("the reply shows whether an email is on the list")
	}
	if len(n.mail.sent) != 1 || n.mail.sent[0].to != "priya@example.com" {
		t.Fatalf("sent %+v", n.mail.sent)
	}
	// Wrong codes look the same too, however many are tried.
	for range 8 {
		x, y := known.post("/code", "code", "abc"), unknown.post("/code", "code", "abc")
		if x.status != http.StatusForbidden || x.status != y.status || x.body != y.body {
			t.Fatal("wrong codes tell the two apart")
		}
	}
	n.phone().get("/").want(200).has("Send my link")
	for _, path := range []string{"/mine", "/items/1", "/state"} {
		if got := n.phone().get(path); got.path != "/" {
			t.Fatalf("%s let a stranger in", path)
		}
	}
}

func TestLinkWorksOnce(t *testing.T) {
	n := newNight(t)
	n.askFor(n.phone(), "priya@example.com")
	link := n.lastMail().link
	if !strings.HasPrefix(link, n.srv.URL+"/in?t=") {
		t.Fatalf("link %q", link)
	}
	path := strings.TrimPrefix(link, n.srv.URL)
	// A scanner opening the link doesn't use it up.
	for range 3 {
		n.phone().get(path).want(200).has("Hi, Priya")
	}
	first, second := n.phone(), n.phone()
	first.post("/in", "t", tokenIn(t, link)).want(200)
	first.get("/mine").want(200).has("Sign out Priya")
	second.post("/in", "t", tokenIn(t, link)).want(http.StatusForbidden)
	second.get(path).want(http.StatusForbidden)
	first.get(path).want(200).has("Tonight's table") // tapping it again is harmless
}

func TestLinkRace(t *testing.T) {
	n := newNight(t)
	n.askFor(n.phone(), "priya@example.com")
	token := tokenIn(t, n.lastMail().link)
	var wg sync.WaitGroup
	wins := make(chan bool, 20)
	for range 20 {
		wg.Go(func() {
			if _, err := n.store.UseLink(token, n.now); err == nil {
				wins <- true
			}
		})
	}
	wg.Wait()
	if len(wins) != 1 {
		t.Fatalf("the link worked %d times", len(wins))
	}
}

func TestLinkExpiresAndIsReplaced(t *testing.T) {
	n := newNight(t)
	p := n.phone()
	n.askFor(p, "priya@example.com")
	old := n.lastMail()
	n.now = n.now.Add(2 * time.Minute)
	n.askFor(p, "priya@example.com")
	n.phone().post("/in", "t", tokenIn(t, old.link)).want(http.StatusForbidden)
	n.now = n.now.Add(15 * time.Minute)
	n.phone().post("/in", "t", tokenIn(t, n.lastMail().link)).want(http.StatusForbidden)
	p.post("/code", "code", n.lastMail().code).want(http.StatusForbidden)
	for _, bad := range []string{"", "x", "' OR 1=1 --", strings.Repeat("A", 43)} {
		n.phone().post("/in", "t", bad).want(http.StatusForbidden)
	}
}

func TestCode(t *testing.T) {
	n := newNight(t)
	p := n.phone()
	n.askFor(p, "priya@example.com")
	n.askFor(p, "priya@example.com") // a double tap sends nothing new and breaks nothing
	if len(n.mail.sent) != 1 {
		t.Fatalf("sent %d emails", len(n.mail.sent))
	}
	code := n.lastMail().code
	if !regexp.MustCompile(`^\d{6}$`).MatchString(code) {
		t.Fatalf("code %q", code)
	}
	// It only works in the browser that asked.
	other := n.phone()
	other.post("/code", "code", code).want(http.StatusForbidden)
	n.askFor(other, "stranger@example.com")
	other.post("/code", "code", code).want(http.StatusForbidden)
	p.post("/code", "code", code[:3]+" "+code[3:]).want(200).has("Tonight's table")
	p.post("/code", "code", code).want(http.StatusForbidden)
}

func TestCodeGuessing(t *testing.T) {
	n := newNight(t)
	p := n.phone()
	n.askFor(p, "priya@example.com")
	m := n.lastMail()
	for i := range maxCodeAttempts {
		wrong := fmt.Sprintf("%06d", i)
		if wrong == m.code {
			wrong = "999999"
		}
		p.post("/code", "code", wrong).want(http.StatusForbidden)
	}
	p.post("/code", "code", m.code).want(http.StatusForbidden) // too late, even though it's right
	p.post("/in", "t", tokenIn(t, m.link)).want(200)           // but guessing can't kill the link
}

func TestInboxFlood(t *testing.T) {
	n := newNight(t)
	for range 20 {
		n.askFor(n.phone(), "priya@example.com")
	}
	if len(n.mail.sent) != 1 {
		t.Fatalf("%d emails in one minute", len(n.mail.sent))
	}
	for range 58 {
		n.now = n.now.Add(time.Minute)
		n.askFor(n.phone(), "priya@example.com")
	}
	if len(n.mail.sent) != maxSendsHour {
		t.Fatalf("%d emails in an hour", len(n.mail.sent))
	}
	for range 22 * 4 {
		n.now = n.now.Add(15 * time.Minute)
		n.askFor(n.phone(), "priya@example.com")
	}
	if len(n.mail.sent) != maxSendsDay {
		t.Fatalf("%d emails in a day", len(n.mail.sent))
	}
	// Flooding one guest doesn't stop another, or the host's QR code.
	n.askFor(n.phone(), "tom@example.com")
	if n.lastMail().to != "tom@example.com" {
		t.Fatal("Tom was locked out")
	}
	n.people["Ricky"].post(fmt.Sprintf("/host/guests/%d/link", n.people["Priya"].guest.ID)).want(200).has("Sign in Priya")
}

func TestSessions(t *testing.T) {
	n := newNight(t)
	p := n.people["Priya"]
	n.now = n.now.Add(12 * time.Hour)
	p.get("/mine").want(200).has("Sign out Priya")
	p.post("/logout").want(200).has("Send my link")
	if p.get("/mine").path != "/" {
		t.Fatal("still signed in")
	}
	n.now = n.now.Add(sessionLife)
	if n.people["Tom"].get("/mine").path != "/" {
		t.Fatal("sessions never end")
	}
	fake := n.phone()
	req := fake.request(http.MethodGet, "/mine", "")
	req.AddCookie(&http.Cookie{Name: "session", Value: strings.Repeat("A", 43)})
	if fake.do(req).path != "/" {
		t.Fatal("a made-up session worked")
	}
	var plain int
	must(t, n.store.db.QueryRow(`SELECT count(*) FROM sessions WHERE length(id_hash) <> 64`).Scan(&plain))
	if plain != 0 {
		t.Fatal("sessions are stored unhashed")
	}
}

func TestCookieFlags(t *testing.T) {
	n := newNight(t)
	a, err := New(Config{Store: n.store, Mailer: n.mail, BaseURL: "https://cheese.example.com:8443/", Now: n.app.Now})
	must(t, err)
	token, _, err := n.store.CreateLogin(n.people["Priya"].guest.ID, newSecret(), n.now, false)
	must(t, err)
	req := httptest.NewRequest(http.MethodPost, "https://cheese.example.com:8443/in", strings.NewReader(form("t", token)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://cheese.example.com:8443")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	c := rec.Header().Get("Set-Cookie")
	for _, want := range []string{"__Host-session=", "HttpOnly", "Secure", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(c, want) {
			t.Errorf("cookie %q lacks %s", c, want)
		}
	}
	if a.BaseURL != "https://cheese.example.com:8443" {
		t.Errorf("base URL %q", a.BaseURL)
	}
}

func TestCrossSite(t *testing.T) {
	n := newNight(t)
	n.open()
	evil := func(h, v string) {
		req := n.people["Ricky"].request(http.MethodPost, "/host/phase/close", "")
		req.Header.Set(h, v)
		n.people["Ricky"].do(req).want(http.StatusForbidden)
	}
	evil("Sec-Fetch-Site", "cross-site")
	evil("Sec-Fetch-Site", "same-site") // another rickyxstar.com site
	evil("Origin", "https://evil.example")
	if ph, _ := n.store.Phase(); ph != PhaseScore {
		t.Fatal("another site closed the scoring")
	}
}

func TestHeaders(t *testing.T) {
	n := newNight(t)
	h := n.phone().get("/").header
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}
	if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", h)
	}
	n.phone().get("/static/app.css").want(200)
	n.phone().get("/static/../server.go").want(404)
	n.phone().get("/healthz").want(200)
}

// Scoring

func TestCantScoreYourOwn(t *testing.T) {
	n := newNight(t)
	n.open()
	for slot := 1; slot <= 3; slot++ {
		num := n.number(fmt.Sprintf("Priya %d", slot))
		for _, who := range []string{"Priya", "Tom"} {
			n.people[who].score(num, "5", "5", "5", "5").want(http.StatusForbidden).has("your partner brought")
			n.people[who].get(fmt.Sprintf("/items/%d", num)).want(http.StatusForbidden)
		}
	}
	if n.scoreCount() != 0 {
		t.Fatal("a couple scored themselves")
	}
	n.people["Jo"].score(n.number("Priya 1"), "5", "5", "5", "5").want(200)
}

func TestOnlyWholeScoresFromOneToFive(t *testing.T) {
	n := newNight(t)
	n.open()
	num, p := n.number("Priya 1"), n.people["Jo"]
	for _, bad := range []string{"0", "6", "-1", "4.5", "05", "+5", "5 ", "", "five", "1e0", "٣", "５", "NaN", "9999999999999999999", "null", "5;5"} {
		for k := range 4 {
			v := []string{"3", "3", "3", "3"}
			v[k] = bad
			p.score(num, v[0], v[1], v[2], v[3]).want(http.StatusBadRequest)
		}
	}
	path := fmt.Sprintf("/items/%d", num)
	p.post(path, "appearance", "3", "aroma", "3", "taste", "3").want(http.StatusBadRequest)
	p.post(path, "appearance", "3", "aroma", "3", "taste", "3", "mouthfeel", "3", "taste", "5").want(http.StatusBadRequest)
	p.post(path).want(http.StatusBadRequest)
	p.post(path + "?appearance=3&aroma=3&taste=3&mouthfeel=3").want(http.StatusBadRequest)
	req := p.request(http.MethodPost, path, `{"appearance":5,"aroma":5,"taste":5,"mouthfeel":5}`)
	req.Header.Set("Content-Type", "application/json")
	p.do(req).want(http.StatusBadRequest)
	if n.scoreCount() != 0 {
		t.Fatal("a bad score was saved")
	}
	// The database refuses them as well, whatever the code above it does.
	for _, bad := range []any{0, 6, 4.5, "x", nil} {
		_, err := n.store.db.Exec(`INSERT INTO scores VALUES (?, (SELECT id FROM items WHERE number = ?), ?, 3, 3, 3, '')`, p.guest.ID, num, bad)
		if err == nil {
			t.Errorf("the database took %v", bad)
		}
	}
}

func TestScoringOnlyWhileOpen(t *testing.T) {
	n := newNight(t)
	n.brought()
	jo := n.people["Jo"]
	jo.score(1, "3", "3", "3", "3").want(http.StatusConflict)
	n.people["Ricky"].post("/host/phase/open").want(200)
	jo.score(n.number("Priya 1"), "3", "3", "3", "3").want(200)
	n.people["Ricky"].post("/host/phase/close").want(200)
	jo.score(n.number("Priya 1"), "5", "5", "5", "5").want(http.StatusConflict)
	jo.score(n.number("Priya 2"), "5", "5", "5", "5").want(http.StatusConflict)
	n.people["Ricky"].post("/host/phase/open").want(http.StatusConflict)
	n.people["Ricky"].post("/host/phase/undo").want(http.StatusConflict)
	n.people["Ricky"].post("/host/phase/share").want(200)
	jo.score(n.number("Priya 1"), "5", "5", "5", "5").want(http.StatusConflict)
	mine, err := n.store.ScoresBy(jo.guest.ID)
	must(t, err)
	if len(mine) != 1 {
		t.Fatalf("%d scores", len(mine))
	}
	for _, sc := range mine {
		if sc.Marks != [4]int{3, 3, 3, 3} {
			t.Fatalf("a score changed after closing: %v", sc.Marks)
		}
	}
}

func TestRescoringReplaces(t *testing.T) {
	n := newNight(t)
	n.open()
	num, jo := n.number("Priya 1"), n.people["Jo"]
	jo.score(num, "1", "1", "1", "1").want(200)
	jo.post(fmt.Sprintf("/items/%d", num), "appearance", "4", "aroma", "3", "taste", "5", "mouthfeel", "4", "note", "Zesty").want(200).has("You gave 4.00")
	if n.scoreCount() != 1 {
		t.Fatal("two scorecards for one cheese")
	}
	jo.get(fmt.Sprintf("/items/%d", num)).want(200).has(`value="Zesty"`)
	n.people["Alex"].get(fmt.Sprintf("/items/%d", num)).want(200).hasNot("Zesty")
	// Only the signed-in person's scorecard can be written, whatever is sent.
	n.people["Alex"].post(fmt.Sprintf("/items/%d", num), "appearance", "1", "aroma", "1", "taste", "1", "mouthfeel", "1",
		"guest", fmt.Sprint(jo.guest.ID), "guest_id", fmt.Sprint(jo.guest.ID)).want(200)
	mine, _ := n.store.ScoresBy(jo.guest.ID)
	for _, sc := range mine {
		if sc.Marks != [4]int{4, 3, 5, 4} {
			t.Fatalf("Alex changed Jo's score to %v", sc.Marks)
		}
	}
}

func TestSameScorecardManyTimesAtOnce(t *testing.T) {
	n := newNight(t)
	n.open()
	num := n.number("Priya 1")
	var wg sync.WaitGroup
	for _, who := range []string{"Jo", "Alex", "Mina", "Lee", "Ricky", "Sam"} {
		for i := range 15 {
			wg.Go(func() {
				must(t, n.store.SaveScore(n.people[who].guest.ID, num, [4]int{i%5 + 1, 1, 1, 1}, ""))
			})
		}
	}
	wg.Wait()
	if c := n.scoreCount(); c != 6 {
		t.Fatalf("%d scorecards from six people", c)
	}
}

func TestClosingRace(t *testing.T) {
	n := newNight(t)
	n.open()
	num, jo := n.number("Priya 1"), n.people["Jo"].guest.ID
	var wg sync.WaitGroup
	closed := make(chan struct{})
	wg.Go(func() { must(t, n.store.CloseScoring()); close(closed) })
	for range 50 {
		wg.Go(func() {
			<-closed
			if err := n.store.SaveScore(jo, num, [4]int{5, 5, 5, 5}, ""); !errors.Is(err, ErrNotOpen) {
				t.Errorf("scored after closing: %v", err)
			}
		})
	}
	wg.Wait()
}

func TestUnknownItems(t *testing.T) {
	n := newNight(t)
	n.open()
	for _, num := range []string{"0", "-1", "13", "999999", "abc", "1.0", "99999999999999999999"} {
		n.people["Jo"].get("/items/" + num).want(http.StatusNotFound)
		n.people["Jo"].post("/items/"+num, "appearance", "3", "aroma", "3", "taste", "3", "mouthfeel", "3").want(http.StatusNotFound)
	}
}

// What people brought

func TestItemsLockWhenScoringOpens(t *testing.T) {
	n := newNight(t)
	n.open()
	n.people["Priya"].post("/mine", "item1", "Swapped", "item2", "Swapped", "item3", "Swapped").want(http.StatusConflict)
	n.people["Priya"].get("/mine").want(200).has("Priya 1", "disabled").hasNot("Swapped")
	n.people["Priya"].post("/mine", "couple", "1", "item1", "Swapped").want(http.StatusConflict)
}

func TestPartnersShareAList(t *testing.T) {
	n := newNight(t)
	n.people["Priya"].post("/mine", "item1", "Gouda").want(200).has("You still have 2 to name")
	n.people["Tom"].get("/mine").want(200).has(`value="Gouda"`)
	n.people["Tom"].post("/mine", "item1", "Gouda", "item3", "Ham", "couple", "1", "couple_id", "1").want(200)
	n.people["Jo"].get("/mine").want(200).hasNot("Gouda", "Ham")
	n.people["Ricky"].get("/mine").want(200).hasNot("Gouda", "Ham")
	n.people["Priya"].post("/mine", "item1", "", "item3", "Ham").want(200)
	items, _ := n.store.Items()
	if len(items) != 1 || items[0].Name != "Ham" {
		t.Fatalf("items %+v", items)
	}
}

func TestWhoBroughtWhatIsSecret(t *testing.T) {
	n := newNight(t)
	for _, c := range couples {
		n.people[c[0]].post("/mine", "item1", "Cheese "+hash(c[0])[:6], "item2", "Cheese "+hash(c[1])[:6], "item3", "Meat "+hash(c[0])[:6]).want(200)
	}
	n.people["Jo"].get("/").want(200).hasNot("Priya", "Tom", "Mina", "Lee")
	n.people["Ricky"].post("/host/phase/open").want(200)
	n.people["Jo"].get("/").want(200).hasNot("Priya", "Tom", "Mina", "Lee")
	n.people["Jo"].get("/state").want(200).hasNot("Priya", "score_")
	// Numbers are shuffled, and cheeses come before meats.
	items, _ := n.store.Items()
	order := map[string]bool{}
	for i, it := range items {
		if it.Number != i+1 || it.Meat() != (i >= 8) {
			t.Fatalf("item %d is %+v", i, it)
		}
	}
	for range 30 {
		must(t, n.store.UndoOpen())
		must(t, n.store.OpenScoring())
		items, _ := n.store.Items()
		var b strings.Builder
		for _, it := range items {
			fmt.Fprint(&b, it.CoupleID)
		}
		order[b.String()] = true
	}
	if len(order) < 10 {
		t.Fatal("the numbers give away who brought what")
	}
}

func TestNastyText(t *testing.T) {
	n := newNight(t)
	p := n.people["Priya"]
	xss := `<script>alert(1)</script>"'><img src=x onerror=alert(1)>`
	p.post("/mine", "item1", xss, "item2", "Käse 🧀 👨‍👩‍👧 naïve", "item3", "{{.Guest.Email}}").want(200)
	n.people["Ricky"].post("/host/phase/open").want(200)
	jo := n.people["Jo"]
	jo.get("/").want(200).hasNot("<script>alert", "<img src=x").has("&lt;script&gt;", "Käse 🧀 👨‍👩‍👧 naïve", "{{.Guest.Email}}")
	jo.get(fmt.Sprintf("/items/%d", n.number(xss))).want(200).hasNot("<script>alert", "<img src=x")
	num := n.number("{{.Guest.Email}}")
	jo.post(fmt.Sprintf("/items/%d", num), "appearance", "3", "aroma", "3", "taste", "3", "mouthfeel", "3", "note", xss).want(200)
	jo.get(fmt.Sprintf("/items/%d", num)).want(200).hasNot("<script>alert", "<img src=x")
	n.people["Ricky"].post("/host/phase/close").want(200)
	for step := range 7 {
		n.people["Ricky"].get(fmt.Sprintf("/reveal?step=%d", step)).want(200).hasNot("<script>alert", "<img src=x")
	}
	n.people["Ricky"].post("/host/phase/share").want(200)
	jo.get("/").want(200).hasNot("<script>alert", "<img src=x")
}

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"  Aged \t\n gouda ": "Aged gouda", "": "", " \u200d\ufe0f ": "", "Brie 🧀": "Brie 🧀", "e\u0301\u0301\u0301\u0301\u0301\u0301": "e\u0301\u0301\u0301", "Comté": "Comté",
	} {
		if got, err := cleanText(in, 60); err != nil || got != want {
			t.Errorf("cleanText(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"a\x00b", "a\u202eb", "a\u200bb", "\xff", "a\u2066b", strings.Repeat("é", 61), "\u3164", "\u2800"} {
		if got, err := cleanText(bad, 60); err == nil {
			t.Errorf("cleanText(%q) let through %q", bad, got)
		}
	}
	if _, err := cleanText(strings.Repeat("🧀", 60), 60); err != nil {
		t.Error(err)
	}
}

func TestCleanEmail(t *testing.T) {
	for _, bad := range []string{"", "a", "a@b", "a@b.c, d@e.f", "Me <a@b.co>", "a@b.co\r\nBcc: x@y.zz", "a b@c.de", "\"a b\"@c.de", strings.Repeat("a", 250) + "@b.co", "ä@b.co"} {
		if got, err := cleanEmail(bad); err == nil {
			t.Errorf("cleanEmail(%q) = %q", bad, got)
		}
	}
	if got, err := cleanEmail(" Pri.Ya+cheese@Example.CO.uk "); err != nil || got != "pri.ya+cheese@example.co.uk" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestTooLongAndTooBig(t *testing.T) {
	n := newNight(t)
	p := n.people["Priya"]
	p.post("/mine", "item1", strings.Repeat("x", 61)).want(http.StatusBadRequest).has("too long")
	p.post("/mine", "item1", strings.Repeat("x", 60)).want(200)
	p.post("/mine", "item1", strings.Repeat("x", 1<<20))
	items, _ := n.store.Items()
	if len(items) > 1 || (len(items) == 1 && len(items[0].Name) != 60) {
		t.Fatalf("items %d", len(items))
	}
}

// The host

func TestOnlyTheHostHosts(t *testing.T) {
	n := newNight(t)
	n.open()
	priya := n.people["Priya"].guest.ID
	gets := []string{"/host", "/host/qr", "/host/items", "/host/phase/close", "/host/phase/open", "/host/phase/new", fmt.Sprintf("/host/guests/%d/remove", priya), "/host/items/1/remove", "/reveal", "/reveal?step=4"}
	posts := []string{"/host/phase/open", "/host/phase/undo", "/host/phase/close", "/host/phase/share", "/host/phase/new", "/host/guests", "/host/items", "/host/items/1/remove", fmt.Sprintf("/host/guests/%d/remove", priya), fmt.Sprintf("/host/guests/%d/link", priya)}
	for _, p := range []*phone{n.people["Jo"], n.people["Sam"], n.phone()} { // Sam is the host's partner
		for _, path := range gets {
			p.get(path).want(http.StatusNotFound).has("nothing here")
		}
		for _, path := range posts {
			p.post(path, "name", "Eve", "email", "eve@example.com", "typed", "new night", "couple", "1", "item1", "Hacked").want(http.StatusNotFound)
		}
	}
	if ph, _ := n.store.Phase(); ph != PhaseScore {
		t.Fatalf("a guest moved the night to %s", ph)
	}
	if gs, _ := n.store.Guests(); len(gs) != 8 {
		t.Fatalf("a guest changed the guest list: %d", len(gs))
	}
	n.people["Jo"].get("/").want(200).hasNot(`href="/host"`)
	// Looking at a page never changes anything.
	for _, path := range gets {
		n.people["Ricky"].get(path)
	}
	if ph, _ := n.store.Phase(); ph != PhaseScore {
		t.Fatal("a GET changed the phase")
	}
}

func TestHostSeesProgressNotScores(t *testing.T) {
	n := newNight(t)
	n.open()
	n.people["Jo"].score(n.number("Priya 1"), "4", "4", "5", "4").want(200)
	n.people["Ricky"].get("/host").want(200).has("1/9", "0/9").hasNot("4.25")
	n.people["Ricky"].get("/").want(200).hasNot("4.25")
	if a := n.people["Ricky"].get("/reveal"); a.path != "/host" {
		t.Fatal("the host saw results while scoring was open")
	}
	n.people["Ricky"].get("/host/phase/close").want(200).has("8 people haven&#39;t finished")
}

func TestGuestList(t *testing.T) {
	n := newNight(t)
	host := n.people["Ricky"]
	add := func(name, email, partner string) answer {
		return host.post("/host/guests", "name", name, "email", email, "partner", partner)
	}
	add("Eve", "PRIYA@example.com", "").want(http.StatusConflict)
	add("Eve", "nope", "").want(http.StatusBadRequest)
	add("", "eve@example.com", "").want(http.StatusBadRequest)
	add("Eve", "eve@example.com", fmt.Sprint(n.people["Priya"].guest.ID)).want(http.StatusConflict) // already a pair
	add("Eve", "eve@example.com", "9999").want(http.StatusConflict)
	add("Eve", "eve@example.com", "x").want(http.StatusBadRequest)
	add("Eve", "eve@example.com", "").want(200).has("eve@example.com")
	host.post(fmt.Sprintf("/host/guests/%d/remove", host.guest.ID)).want(http.StatusForbidden)
	host.post("/host/guests/9999/remove").want(http.StatusNotFound)
	host.get("/host/guests/abc/remove").want(http.StatusNotFound)
}

func TestRemovedGuestIsOut(t *testing.T) {
	n := newNight(t)
	n.open()
	jo := n.people["Jo"]
	jo.score(n.number("Priya 1"), "1", "1", "1", "1").want(200)
	n.askFor(n.phone(), "jo@example.com")
	link := n.lastMail().link
	n.people["Ricky"].post(fmt.Sprintf("/host/guests/%d/remove", jo.guest.ID)).want(200)
	if jo.get("/mine").path != "/" || n.scoreCount() != 0 {
		t.Fatal("Jo is still in")
	}
	jo.score(n.number("Priya 1"), "1", "1", "1", "1")
	n.phone().post("/in", "t", tokenIn(t, link)).want(http.StatusForbidden)
	before := len(n.mail.sent)
	n.now = n.now.Add(time.Hour)
	n.askFor(n.phone(), "jo@example.com")
	if n.scoreCount() != 0 || len(n.mail.sent) != before {
		t.Fatal("Jo got back in")
	}
	n.people["Ricky"].post("/host/guests", "name", "Jo", "email", "jo@example.com", "partner", fmt.Sprint(n.people["Alex"].guest.ID)).want(200)
	n.askFor(n.phone(), "jo@example.com")
	if len(n.mail.sent) != before+1 {
		t.Fatal("Jo couldn't be invited back")
	}
}

func TestLateArrivals(t *testing.T) {
	n := newNight(t)
	for _, c := range couples[:3] {
		n.people[c[0]].post("/mine", "item1", c[0]+" 1", "item2", c[0]+" 2", "item3", c[0]+" 3").want(200)
	}
	host := n.people["Ricky"]
	host.get("/host/phase/open").want(200).has("Mina and Lee (3 missing)")
	host.post("/host/phase/open").want(200)
	mina := fmt.Sprint(n.people["Mina"].guest.CoupleID)
	host.post("/host/items", "couple", mina, "item1", "Late brie", "item3", "Late ham").want(200)
	if num := n.number("Late brie"); num != 10 {
		t.Fatalf("number %d", num)
	}
	n.people["Mina"].score(n.number("Late brie"), "5", "5", "5", "5").want(http.StatusForbidden)
	n.people["Jo"].score(n.number("Late brie"), "4", "4", "4", "4").want(200)
	// Fixing a name keeps its scores. Leaving a box empty doesn't delete.
	host.post("/host/items", "couple", mina, "item1", "Late Brie de Meaux").want(200)
	if n.scoreCount() != 1 || n.number("Late ham") == 0 {
		t.Fatal("renaming lost something")
	}
	host.post(fmt.Sprintf("/host/items/%d/remove", n.number("Late Brie de Meaux"))).want(200)
	if n.scoreCount() != 0 {
		t.Fatal("scores outlived their cheese")
	}
	host.post("/host/items", "couple", "9999", "item1", "Ghost").want(http.StatusNotFound)
	host.post("/host/phase/close").want(200)
	host.post("/host/items", "couple", mina, "item1", "Too late").want(http.StatusConflict)
	host.post("/host/items/1/remove").want(http.StatusNotFound)
}

func TestUndoOpen(t *testing.T) {
	n := newNight(t)
	n.open()
	host := n.people["Ricky"]
	host.post("/host/phase/undo").want(200)
	n.people["Priya"].post("/mine", "item1", "Changed").want(200)
	host.post("/host/phase/open").want(200)
	n.people["Jo"].score(n.number("Changed"), "3", "3", "3", "3").want(200)
	host.post("/host/phase/undo").want(http.StatusConflict)
	n.people["Jo"].score(n.number("Changed"), "4", "4", "4", "4").want(200)
}

// Results

func TestResultsStaySecretUntilShared(t *testing.T) {
	n := newNight(t)
	n.open()
	for _, who := range []string{"Jo", "Alex", "Mina"} {
		n.people[who].score(n.number("Priya 1"), "4", "4", "5", "4").want(200)
	}
	host, jo := n.people["Ricky"], n.people["Jo"]
	secret := []string{"4.25", "Priya and Tom", "Best cheese", "Final scores", "out of 15"}
	pry := func(when string) {
		for _, path := range []string{"/", "/mine", "/state", "/results", "/reveal", "/reveal?step=3", "/host", "/items/" + fmt.Sprint(n.number("Priya 2"))} {
			a := n.people["Lee"].get(path) // Lee hasn't scored it, so sees no 4.25 of their own
			a.what = when + ": " + a.what
			a.hasNot(secret...)
		}
	}
	pry("scoring")
	host.post("/host/phase/close").want(200).has("Ready for the results?")
	pry("announcing")
	jo.get("/").want(200).has("Eyes on the TV")
	jo.post("/host/phase/share").want(http.StatusNotFound)
	host.get("/reveal?step=1").want(200)
	pry("mid-reveal")
	host.post("/host/phase/share").want(200).has("Final scores")
	jo.get("/").want(200).has("Final scores", "Priya and Tom", "4.25")
	jo.get("/reveal").want(http.StatusNotFound)
	n.phone().get("/").want(200).hasNot(secret...)
}

func rat(s string) *big.Rat { r, _ := new(big.Rat).SetString(s); return r }

func TestResultsMaths(t *testing.T) {
	guests := []Guest{{ID: 1, CoupleID: 1}, {ID: 2, CoupleID: 1}, {ID: 3, CoupleID: 2}, {ID: 4, CoupleID: 2}, {ID: 5, CoupleID: 3}, {ID: 6, CoupleID: 3}, {ID: 7, CoupleID: 4}, {ID: 8, CoupleID: 4}}
	names := map[int64]string{1: "A", 2: "B", 3: "C", 4: "D"}
	items := []Item{{1, 1, 1, "a1", 1}, {2, 2, 1, "b1", 2}, {3, 3, 1, "c1", 3}, {4, 4, 1, "d1", 4}, {5, 1, 3, "a3", 5}, {6, 2, 3, "b3", 6}}
	give := func(item int64, m [4]int, ids ...int64) (out []Score) {
		for _, id := range ids {
			out = append(out, Score{GuestID: id, ItemID: item, Marks: m})
		}
		return
	}
	var sc []Score
	sc = append(sc, give(1, [4]int{5, 5, 3, 3}, 3, 4, 5)...)    // 4, taste 3
	sc = append(sc, give(2, [4]int{3, 3, 5, 5}, 1, 2, 5)...)    // 4, taste 5: wins the tie
	sc = append(sc, give(3, [4]int{5, 5, 5, 5}, 1, 2)...)       // 5, but only two scorecards
	sc = append(sc, give(4, [4]int{2, 2, 2, 3}, 1, 2, 3, 4)...) // 2.25
	sc = append(sc, give(5, [4]int{1, 2, 3, 4}, 3, 4, 5, 6)...) // 2.5
	sc = append(sc, give(6, [4]int{1, 2, 3, 4}, 1, 2, 5, 6)...) // 2.5, level on taste too
	r := tally(items, sc, guests, names)

	var got []string
	for _, x := range r.Cheeses {
		got = append(got, fmt.Sprint(x.Name, " ", x.Place, " ", x.Total.FloatString(2)))
	}
	if want := "b1 1 4.00,a1 2 4.00,d1 3 2.25,c1 0 5.00"; strings.Join(got, ",") != want {
		t.Errorf("cheeses %v, want %s", got, want)
	}
	if r.Meats[0].Place != 1 || r.Meats[1].Place != 1 {
		t.Errorf("level meats should share: %+v", r.Meats)
	}
	// B beats A on taste after both total 6.5. C's 5 still counts for C.
	if r.Couples[0].Name != "B" || r.Couples[0].Total.Cmp(rat("13/2")) != 0 || r.Couples[1].Name != "A" || r.Couples[1].Place != 2 || r.Couples[2].Total.Cmp(rat("5")) != 0 {
		t.Errorf("couples %+v", r.Couples)
	}
	var places []string
	for _, s := range r.Slides() {
		places = append(places, s.Place)
	}
	if want := "Scoring is closed,Best meat, shared,Third place,Second place,Best cheese,Winning couple"; strings.Join(places, ",") != want {
		t.Errorf("slides %v", places)
	}
}

func TestSharedPlaces(t *testing.T) {
	var guests []Guest
	for i := range int64(8) {
		guests = append(guests, Guest{ID: i + 1, CoupleID: i/2 + 1})
	}
	names := map[int64]string{1: "A", 2: "B", 3: "C", 4: "D"}
	var items []Item
	var sc []Score
	for c := range int64(4) {
		items = append(items, Item{ID: c + 1, CoupleID: c + 1, Slot: 1, Name: names[c+1], Number: int(c + 1)})
		for _, g := range guests {
			if g.CoupleID != c+1 {
				sc = append(sc, Score{GuestID: g.ID, ItemID: c + 1, Marks: [4]int{4, 4, 4, 4}})
			}
		}
	}
	r := tally(items, sc, guests, names)
	slides := r.Slides()
	if len(slides) != 3 || slides[1].Place != "Best cheese, shared" || len(slides[1].Names) != 4 || slides[2].Place != "Winning couples, shared" {
		t.Errorf("slides %+v", slides)
	}
	// Thirds add up exactly, so rounding can't break or make a tie.
	if r.Couples[3].Place != 1 {
		t.Errorf("couples %+v", r.Couples)
	}
	empty := tally(items, nil, guests, names)
	if s := empty.Slides(); len(s) != 2 || s[1].Place != "No winners" || empty.Couples[0].Place != 0 {
		t.Errorf("empty night: %+v", s)
	}
	if s := (Results{}).Slides(); len(s) != 2 {
		t.Errorf("no items: %+v", s)
	}
}

func TestSmallTrialRunStillHasWinners(t *testing.T) {
	if cardsNeeded(6) != 3 || cardsNeeded(2) != 2 || cardsNeeded(1) != 1 || cardsNeeded(0) != 1 {
		t.Fatal("wrong number of scorecards needed")
	}
}

// Running the thing

func TestRestartKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a b?.db") // awkward on purpose
	now := time.Now()
	s, err := OpenStore(path)
	must(t, err)
	must(t, s.EnsureHost("Ricky", "ricky@example.com"))
	must(t, s.AddGuest("Priya", "priya@example.com", 0))
	p, err := s.GuestByEmail("priya@example.com")
	must(t, err)
	h, _ := s.GuestByEmail("ricky@example.com")
	must(t, s.SetItems(h.CoupleID, [3]string{"Gouda"}, false))
	must(t, s.OpenScoring())
	must(t, s.SaveScore(p.ID, 1, [4]int{5, 4, 3, 2}, "hi"))
	token, _, err := s.CreateLogin(p.ID, "b", now, false)
	must(t, err)
	session, err := s.UseLink(token, now)
	must(t, err)
	// No Close: this is what a crash looks like to the next process.
	s2, err := OpenStore(path)
	must(t, err)
	defer s2.Close()
	defer s.Close()
	must(t, s2.EnsureHost("Ricky", "ricky@example.com"))
	if ph, _ := s2.Phase(); ph != PhaseScore {
		t.Fatalf("phase %s", ph)
	}
	if g, err := s2.SessionGuest(session, now); err != nil || g.Name != "Priya" {
		t.Fatal("Priya was signed out")
	}
	mine, _ := s2.ScoresBy(p.ID)
	if len(mine) != 1 {
		t.Fatal("scores were lost")
	}
	if gs, _ := s2.Guests(); len(gs) != 2 {
		t.Fatalf("%d guests", len(gs))
	}
}

func TestNewHost(t *testing.T) {
	n := newNight(t)
	must(t, n.store.EnsureHost("Priya", "priya@example.com"))
	n.people["Priya"].get("/host").want(200)
	n.people["Ricky"].get("/host").want(http.StatusNotFound)
	if gs, _ := n.store.Guests(); len(gs) != 8 {
		t.Fatalf("%d guests", len(gs))
	}
}

func TestNewNightKeepsABackup(t *testing.T) {
	n := newNight(t)
	n.open()
	host := n.people["Ricky"]
	n.people["Jo"].score(n.number("Priya 1"), "4", "4", "4", "4").want(200)
	host.post("/host/phase/new", "typed", "new night").want(http.StatusConflict) // not mid-party
	if n.scoreCount() != 1 {
		t.Fatal("scores were wiped mid-party")
	}
	host.post("/host/phase/close").want(200)
	host.post("/host/phase/share").want(200)
	host.post("/host/phase/new").want(http.StatusBadRequest)
	nightBefore, _ := setting(n.store.db, "night")
	n.now = n.now.Add(time.Second)
	host.post("/host/phase/new", "typed", " New Night ").want(200)
	nightAfter, _ := setting(n.store.db, "night")
	items, _ := n.store.Items()
	if n.scoreCount() != 0 || len(items) != 0 || nightBefore == nightAfter {
		t.Fatal("the new night isn't new")
	}
	n.people["Priya"].get("/mine").want(200).has("Sign out Priya")

	// The backup opens as a working database with everything in it.
	files, _ := filepath.Glob(filepath.Join(n.app.BackupDir, "*.db"))
	if len(files) != 2 {
		t.Fatalf("backups %v", files)
	}
	old, err := OpenStore(files[len(files)-1])
	must(t, err)
	defer old.Close()
	var c int
	must(t, old.db.QueryRow(`SELECT count(*) FROM scores`).Scan(&c))
	if ph, _ := old.Phase(); c != 1 || ph != PhaseShared {
		t.Fatalf("restored %d scores in phase %s", c, ph)
	}
}

func TestBackupsArePruned(t *testing.T) {
	n := newNight(t)
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "keep-me.txt"), nil, 0o600))
	for i := range 6 {
		must(t, n.store.Backup(dir, n.now.Add(time.Duration(i)*time.Minute), 3))
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 4 {
		t.Fatalf("%d files", len(files))
	}
}

func TestStateTellsGuestsLittle(t *testing.T) {
	n := newNight(t)
	n.open()
	jo, host := n.people["Jo"], n.people["Ricky"]
	before, hostBefore := jo.get("/state").want(200).body, host.get("/state").want(200).body
	n.people["Priya"].score(n.number("Mina 1"), "5", "5", "5", "5").want(200)
	if jo.get("/state").body != before {
		t.Fatal("guests can watch others score")
	}
	if host.get("/state").body == hostBefore {
		t.Fatal("the host's page wouldn't update")
	}
	var m map[string]string
	must(t, json.Unmarshal([]byte(before), &m))
	if len(m) != 2 {
		t.Fatalf("state %v", m)
	}
	req := n.phone().request(http.MethodPost, "/items/1", "")
	req.Header.Set("Accept", "application/json")
	n.phone().do(req).want(http.StatusUnauthorized).has("signed out")
}

func TestMailFailureIsShownToTheHost(t *testing.T) {
	n := newNight(t)
	n.mail.err = errors.New("no")
	n.askFor(n.phone(), "priya@example.com")
	n.people["Ricky"].get("/host").want(200).has("email failed")
}

func TestResend(t *testing.T) {
	var got map[string]any
	var keys []string
	fail := 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if fail > 0 {
			fail--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("Authorization") != "Bearer key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		fmt.Fprint(w, `{"id":"1"}`)
	}))
	defer srv.Close()
	m := Resend{Key: "key", From: "Cheese Night <cheese@example.com>", URL: srv.URL, Client: srv.Client()}
	must(t, m.SendSignIn(context.Background(), "priya@example.com", "Priya <b>", "https://x.example/in?t=abc", "123456"))
	html, text := got["html"].(string), got["text"].(string)
	if !strings.Contains(html, "123456") || !strings.Contains(html, `href="https://x.example/in?t=abc"`) || strings.Contains(html, "Priya <b>") || !strings.Contains(text, "https://x.example/in?t=abc") {
		t.Errorf("email %v", got)
	}
	if len(keys) != 3 || keys[0] != keys[2] || keys[0] == "" {
		t.Errorf("idempotency keys %v", keys)
	}
	m.Key = "wrong"
	if err := m.SendSignIn(context.Background(), "p@example.com", "P", "l", "1"); err == nil || len(keys) != 4 {
		t.Errorf("a refused email: %v after %d calls", err, len(keys)-3)
	}
}

func TestConfig(t *testing.T) {
	for _, bad := range []string{"", "cheese.example.com", "ftp://x.example", "https://x.example/path"} {
		if _, err := New(Config{BaseURL: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, _, err := CleanHost("Ricky", ""); err == nil {
		t.Error("accepted no host email")
	}
	if statusCode, ok := statusFor(sql.ErrConnDone); ok || statusCode != 500 {
		t.Error("a database fault would be shown to guests")
	}
}
