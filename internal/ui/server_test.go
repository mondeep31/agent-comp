package ui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/mondeep31/agent-comp/internal/ui"
)

type seen struct {
	mu     sync.Mutex
	path   string
	auth   string
	cookie string
	origin string
}

func setup(t *testing.T) (*httptest.Server, *ui.Server, *seen) {
	t.Helper()
	got := &seen{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.mu.Lock()
		got.path, got.auth, got.cookie, got.origin = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get("Origin")
		got.mu.Unlock()
		if r.URL.Path == "/v1/echo/ws" {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			typ, b, err := c.Read(r.Context())
			if err == nil {
				_ = c.Write(r.Context(), typ, b)
			}
			return
		}
		_, _ = io.WriteString(w, `{"sandboxes":[]}`)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ui.New(ui.Options{Upstream: u, APIKey: "ac_secret"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv, s, got
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func TestSessionLink(t *testing.T) {
	srv, s, _ := setup(t)
	c := &http.Client{CheckRedirect: noRedirect}
	tests := []struct {
		name       string
		token      string
		wantStatus int
		wantCookie bool
	}{
		{name: "valid", token: s.Session(), wantStatus: http.StatusSeeOther, wantCookie: true},
		{name: "wrong", token: "nope", wantStatus: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/?t="+tt.token, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			var ck *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == "acui" {
					ck = c
				}
			}
			if (ck != nil) != tt.wantCookie {
				t.Fatalf("cookie = %v, want %v", ck, tt.wantCookie)
			}
			if ck != nil && (!ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode) {
				t.Fatalf("cookie flags: %+v", ck)
			}
		})
	}
}

func TestPageServed(t *testing.T) {
	srv, _, _ := setup(t)
	for _, p := range []string{"/", "/app.js", "/style.css"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
		if p == "/" && !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("no CSP on the page")
		}
	}
}

func TestAPIProxy(t *testing.T) {
	srv, s, got := setup(t)
	cookie := "acui=" + s.Session()
	tests := []struct {
		name       string
		host       string
		cookie     string
		origin     string
		wantStatus int
	}{
		{name: "ok", cookie: cookie, wantStatus: http.StatusOK},
		{name: "same origin", cookie: cookie, origin: srv.URL, wantStatus: http.StatusOK},
		{name: "no cookie", wantStatus: http.StatusForbidden},
		{name: "wrong cookie", cookie: "acui=nope", wantStatus: http.StatusForbidden},
		{name: "cross origin", cookie: cookie, origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "rebinding host", host: "evil.example", cookie: cookie, wantStatus: http.StatusForbidden},
		{name: "localhost host", host: "localhost", cookie: cookie, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/sandboxes", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tt.host != "" {
				req.Host = tt.host
			}
			if tt.cookie != "" {
				req.Header.Set("Cookie", tt.cookie)
			}
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
		})
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	if got.path != "/v1/sandboxes" || got.auth != "Bearer ac_secret" || got.cookie != "" || got.origin != "" {
		t.Fatalf("upstream saw path=%q auth=%q cookie=%q origin=%q", got.path, got.auth, got.cookie, got.origin)
	}
}

func TestWebSocketProxy(t *testing.T) {
	srv, s, got := setup(t)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/echo/ws"
	hdr := func(origin string) http.Header {
		h := http.Header{"Cookie": {"acui=" + s.Session()}}
		if origin != "" {
			h.Set("Origin", origin)
		}
		return h
	}

	c, resp, err := websocket.Dial(t.Context(), wsURL, &websocket.DialOptions{HTTPHeader: hdr(srv.URL)})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if err := c.Write(t.Context(), websocket.MessageBinary, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, b, err := c.Read(t.Context()); err != nil || string(b) != "ping" {
		t.Fatalf("echo = %q, %v", b, err)
	}
	got.mu.Lock()
	if got.auth != "Bearer ac_secret" {
		t.Errorf("upstream auth = %q", got.auth)
	}
	got.mu.Unlock()

	_, resp, err = websocket.Dial(t.Context(), wsURL, &websocket.DialOptions{HTTPHeader: hdr("https://evil.example")})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin upgrade was not refused: %v", err)
	}
}

func TestNewValidates(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:8080")
	if _, err := ui.New(ui.Options{Upstream: u}); err == nil {
		t.Fatal("no key accepted")
	}
	if _, err := ui.New(ui.Options{APIKey: "k"}); err == nil {
		t.Fatal("no upstream accepted")
	}
}
