package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const baseYAML = `
login: someone
cursus: 21
hide: [exam-rank-*]
projects:
  noapp: {title: No App, description: "<script>alert(1)</script>", repo: "javascript:alert(1)"}
`

func newTestCatalog(t *testing.T, yaml string) *Catalog {
	t.Helper()
	c, err := NewCatalog(nil, "", "", []byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// appCatalog has one project, "app", served by h.
func appCatalog(t *testing.T, h http.HandlerFunc) (*Catalog, http.Handler, *httptest.Server) {
	t.Helper()
	app := httptest.NewServer(h)
	t.Cleanup(app.Close)
	u, _ := url.Parse(app.URL)
	c := newTestCatalog(t, baseYAML+"  app: {title: My App, port: "+u.Port()+"}\n")
	c.appHost = u.Hostname()
	return c, newHandler(c, u.Hostname()), app
}

func do(h http.Handler, method, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func intraProject(slug string, mark int, validated bool, markedAt string) ProjectUser {
	var u ProjectUser
	u.Status, u.FinalMark, u.Validated, u.CursusIDs = "finished", &mark, &validated, []int{21}
	at, err := time.Parse(time.DateOnly, markedAt)
	if err != nil {
		panic(err)
	}
	u.MarkedAt = &at
	u.Project.Name, u.Project.Slug = slug, slug
	return u
}

func TestEmbeddedProjectsYAMLIsValid(t *testing.T) {
	newTestCatalog(t, string(embeddedProjects))
}

func TestPages(t *testing.T) {
	h := newHandler(newTestCatalog(t, baseYAML), "")
	for _, tc := range []struct {
		path, contains string
		status         int
	}{
		{"/", `href="/noapp/about"`, 200},
		{"/noapp/about", "No App", 200},
		{"/missing/about", "No project called", 404},
		{"/healthz", "ok", 200},
		{"/favicon.ico", "<svg", 200},
	} {
		w := do(h, "GET", tc.path)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.contains) {
			t.Errorf("GET %s = %d, want %d containing %q; body:\n%s", tc.path, w.Code, tc.status, tc.contains, w.Body)
		}
	}
}

func TestPagesEscapeUntrustedText(t *testing.T) {
	h := newHandler(newTestCatalog(t, baseYAML), "")
	for _, path := range []string{"/noapp/about", "/%3Cscript%3Ealert(1)%3C%2Fscript%3E/about"} {
		body := do(h, "GET", path).Body.String()
		if strings.Contains(body, "<script") || strings.Contains(body, "javascript:") {
			t.Errorf("GET %s: unescaped markup in\n%s", path, body)
		}
	}
}

func TestPagesSendSecurityHeaders(t *testing.T) {
	h := newHandler(newTestCatalog(t, baseYAML), "")
	for _, path := range []string{"/", "/noapp/about", "/missing/about"} {
		hd := do(h, "GET", path).Header()
		if hd.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(hd.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("GET %s: missing security headers: %v", path, hd)
		}
	}
}

// /%2Fevil.com used to answer "Location: //evil.com/about": an open redirect.
func TestRedirectStaysOnSite(t *testing.T) {
	h := newHandler(newTestCatalog(t, baseYAML), "")
	if got := do(h, "GET", "/noapp").Header().Get("Location"); got != "/noapp/about" {
		t.Errorf("/noapp redirects to %q", got)
	}
	for _, path := range []string{"/%2Fevil.com", "/%5Cevil.com", "/%2F%2Fevil.com/x", "/%5C%5Cevil.com", "/%09%2Fevil.com"} {
		loc := do(h, "GET", path).Header().Get("Location")
		// Browsers read a backslash as a slash and drop tabs and newlines.
		seen := strings.NewReplacer(`\`, "/", "\t", "", "\n", "", "\r", "").Replace(loc)
		if u, err := url.Parse(seen); err != nil || u.Host != "" || strings.HasPrefix(seen, "//") {
			t.Errorf("GET %s leaves the site: Location %q", path, loc)
		}
	}
}

func TestProxyForwardsRequest(t *testing.T) {
	_, h, _ := appCatalog(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s host=%s proto=%s body=%s", r.Method, r.RequestURI, r.Host, r.Header.Get("X-Forwarded-Proto"), body)
	})
	r := httptest.NewRequest("POST", "http://42.example/app/a%2Fb?q=1", strings.NewReader("hi"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got, want := w.Body.String(), "POST /app/a%2Fb?q=1 host=42.example proto=https body=hi"; got != want {
		t.Errorf("app saw %q, want %q", got, want)
	}
	if csp := w.Header().Get("Content-Security-Policy"); csp != "" {
		t.Errorf("the portal's CSP leaked onto an app response: %q", csp)
	}
}

func TestProxyShowsInfoPageWhenAppIsDown(t *testing.T) {
	var status atomic.Int32
	_, h, app := appCatalog(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	})
	check := func(name string) {
		w := do(h, "GET", "/app/main.js")
		if w.Code != 503 || !strings.Contains(w.Body.String(), "running right now") || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: got %d %v", name, w.Code, w.Header())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: the offline page may be cached: %v", name, w.Header())
		}
		// "app" has no repo: do not promise one.
		if strings.Contains(w.Body.String(), "code is on GitHub") {
			t.Errorf("%s: mentions GitHub for a project without a repo", name)
		}
	}
	for _, s := range []int{502, 503, 504} {
		status.Store(int32(s))
		check(strconv.Itoa(s))
	}
	// Any other error is the app's own answer.
	status.Store(500)
	if w := do(h, "GET", "/app/"); w.Code != 500 {
		t.Errorf("app's 500 became %d", w.Code)
	}
	app.Close()
	check("connection refused")
}

func TestProjectsMergeIntraAndYAML(t *testing.T) {
	c := newTestCatalog(t, `
login: someone
cursus: 21
hide: [exam-rank-*]
projects:
  libft: {title: Nice libft}
  renamed: {slug: 42cursus-original}
  fresh: {}
`)
	parent, child := 1, intraProject("child", 100, true, "2024-01-01")
	child.Project.ParentID = &parent
	other := intraProject("piscine", 100, true, "2024-01-01")
	other.CursusIDs = []int{9}
	c.users = []ProjectUser{
		child, other,
		intraProject("exam-rank-02", 100, true, "2024-01-01"),
		intraProject("42cursus-libft", 125, true, "2023-01-01"),
		intraProject("42cursus-original", 40, false, "2024-01-01"),
	}
	var got []string
	for _, p := range c.Projects() {
		got = append(got, strings.Join([]string{p.Key, p.Title, p.StatusLabel(), p.MarkText()}, "|"))
	}
	want := []string{"fresh|fresh|In progress|", "renamed|42cursus-original|Failed|40", "libft|Nice libft|Validated|125"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// Projects without dates tie; map iteration used to reshuffle them on every request.
func TestProjectsOrderIsStable(t *testing.T) {
	c := newTestCatalog(t, string(embeddedProjects))
	keys := func() (out []string) {
		for _, p := range c.Projects() {
			out = append(out, p.Key)
		}
		return out
	}
	first := keys()
	for range 20 {
		if again := keys(); !slices.Equal(first, again) {
			t.Fatalf("order changed between calls:\n%v\n%v", first, again)
		}
	}
}

// A project being retried keeps its old mark date on the intra.
func TestCompletedOnlyWhenFinished(t *testing.T) {
	c := newTestCatalog(t, baseYAML)
	u := intraProject("noapp", 0, false, "2024-01-01")
	c.users = []ProjectUser{u}
	h := newHandler(c, "")
	if !strings.Contains(do(h, "GET", "/noapp/about").Body.String(), "Completed") {
		t.Error("finished project has no completion date")
	}
	u.Status = "in_progress"
	c.users = []ProjectUser{u}
	if strings.Contains(do(h, "GET", "/noapp/about").Body.String(), "Completed") {
		t.Error("in-progress project shown as completed")
	}
}

func TestRefreshConfigKeepsLastGoodCopy(t *testing.T) {
	var body atomic.Value
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		io.WriteString(w, body.Load().(string))
	}))
	defer srv.Close()
	good := "login: someone\ncursus: 21\nprojects:\n  updated: {port: 4201}\n"

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"server error", good, 500},
		{"empty body", "", 200},
		{"comments only", "# nothing\n", 200},
		{"html", "<!doctype html><p>hi", 200},
		{"broken yaml", "projects: [", 200},
		{"no login", "cursus: 21\nprojects: {a: {}}\n", 200},
		{"no cursus", "login: x\nprojects: {a: {}}\n", 200},
		{"no projects", "login: x\ncursus: 21\n", 200},
		{"port too high", "login: x\ncursus: 21\nprojects: {a: {port: 70000}}\n", 200},
		{"negative port", "login: x\ncursus: 21\nprojects: {a: {port: -1}}\n", 200},
		{"over the size limit", good + strings.Repeat("# padding\n", 1<<17), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCatalog(t, baseYAML)
			c.projectsURL = srv.URL
			body.Store(tc.body)
			status.Store(int32(tc.status))
			c.refreshConfig(context.Background())
			if ps := c.Projects(); len(ps) != 1 || ps[0].Key != "noapp" {
				t.Errorf("bad refresh replaced the catalog: %+v", ps)
			}
		})
	}

	c := newTestCatalog(t, baseYAML)
	c.projectsURL = srv.URL
	body.Store(good)
	status.Store(200)
	c.refreshConfig(context.Background())
	if c.Port("updated") != 4201 {
		t.Error("good refresh was not applied")
	}
}

// fakeIntra issues tokens t1, t2, ... and lets the test decide what each page answers.
func fakeIntra(t *testing.T, page func(w http.ResponseWriter, token string, n int)) (*Intra, *atomic.Int32) {
	t.Helper()
	var tokens atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "uid" || r.FormValue("client_secret") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"access_token":"t%d","expires_in":7200}`, tokens.Add(1))
	})
	mux.HandleFunc("GET /v2/users/someone/projects_users", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.FormValue("page[number]"))
		page(w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), n)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	in := NewIntra("uid", "secret")
	in.api = srv.URL
	return in, &tokens
}

func TestIntraReadsAllPagesWithOneToken(t *testing.T) {
	in, tokens := fakeIntra(t, func(w http.ResponseWriter, _ string, n int) {
		json.NewEncoder(w).Encode(make([]ProjectUser, map[int]int{1: 100, 2: 7}[n]))
	})
	for range 2 {
		users, err := in.ProjectsUsers(context.Background(), "someone")
		if err != nil || len(users) != 107 {
			t.Fatalf("got %d users, err %v", len(users), err)
		}
	}
	if tokens.Load() != 1 {
		t.Errorf("asked for %d tokens, want 1", tokens.Load())
	}
}

// A token revoked before its expiry used to fail every refresh until it expired.
func TestIntraRenewsRejectedToken(t *testing.T) {
	in, tokens := fakeIntra(t, func(w http.ResponseWriter, token string, n int) {
		if token == "t1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, "[{}]")
	})
	users, err := in.ProjectsUsers(context.Background(), "someone")
	if err != nil || len(users) != 1 || tokens.Load() != 2 {
		t.Errorf("got %d users, %d tokens, err %v", len(users), tokens.Load(), err)
	}
}

func TestIntraGivesUpWhenEveryTokenIsRejected(t *testing.T) {
	in, tokens := fakeIntra(t, func(w http.ResponseWriter, _ string, _ int) { w.WriteHeader(http.StatusUnauthorized) })
	if _, err := in.ProjectsUsers(context.Background(), "someone"); err == nil {
		t.Error("no error")
	}
	if tokens.Load() > 2 {
		t.Errorf("asked for %d tokens", tokens.Load())
	}
}

// A failed first refresh used to leave the site without intra data for 30 minutes.
func TestRunRetriesFailedRefreshSoon(t *testing.T) {
	var calls atomic.Int32
	in, _ := fakeIntra(t, func(w http.ResponseWriter, _ string, _ int) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		io.WriteString(w, `[{"status":"finished","validated?":true,"cursus_ids":[21],"project":{"name":"Done","slug":"done"}}]`)
	})
	c := newTestCatalog(t, baseYAML)
	c.intra, c.retryEvery = in, 10*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := c.Project("done"); ok {
			time.Sleep(50 * time.Millisecond)
			if n := calls.Load(); n != 2 {
				t.Errorf("%d intra calls: still on the retry interval after a success", n)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the failed refresh was not retried")
}

// Readers during refreshes: only meaningful with -race.
func TestConcurrentReadsAndRefreshes(t *testing.T) {
	yaml, err := os.ReadFile("projects.yaml")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(yaml) }))
	defer srv.Close()
	c := newTestCatalog(t, baseYAML)
	c.projectsURL = srv.URL
	h := newHandler(c, "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			c.refreshConfig(context.Background())
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			do(h, "GET", "/")
		}
	}
}

// The process used to exit as soon as shutdown began, cutting requests in flight.
func TestServeDrainsRequestsOnShutdown(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "done")
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, ln) }()
	body := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			body <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		body <- string(b)
	}()
	<-started
	cancel()
	select {
	case <-served:
		t.Error("serve returned with a request still in flight")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if got := <-body; got != "done" {
		t.Errorf("in-flight request got %q", got)
	}
}
