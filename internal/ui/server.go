// Package ui serves the local watch UI behind `acctl ui`.
//
// The page and its assets are embedded. Requests under /api/ are proxied to
// the acd API (/v1/) with the user's API key added, so the key never reaches
// the browser. The server only listens on loopback, and every API request
// must carry the session cookie handed out through the one-time URL that
// acctl prints. It also checks the Host header, which blocks DNS rebinding,
// and the Origin of WebSocket upgrades.
package ui

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

//go:embed static
var static embed.FS

const cookieName = "acui"

// Options configures the UI server.
type Options struct {
	// Upstream is the acd base URL, e.g. https://computers.example.com.
	Upstream *url.URL
	// APIKey is sent upstream as the bearer token.
	APIKey string
	Logger *slog.Logger
}

// Server is the UI's HTTP handler.
type Server struct {
	opts    Options
	session string
	log     *slog.Logger
	proxy   *httputil.ReverseProxy
	assets  http.Handler
}

// New creates a server with a fresh random session token.
func New(opts Options) (*Server, error) {
	if opts.Upstream == nil || opts.Upstream.Host == "" {
		return nil, errors.New("ui: upstream URL is required")
	}
	if opts.APIKey == "" {
		return nil, errors.New("ui: API key is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	sub, err := fs.Sub(static, "static")
	if err != nil {
		return nil, err
	}
	s := &Server{
		opts:    opts,
		session: hex.EncodeToString(b[:]),
		log:     opts.Logger.With("component", "ui"),
		assets:  http.FileServerFS(sub),
	}
	up := opts.Upstream
	base := strings.TrimSuffix(up.Path, "/")
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = up.Scheme
			pr.Out.URL.Host = up.Host
			pr.Out.URL.Path = base + "/v1/" + strings.TrimPrefix(pr.In.URL.Path, "/api/")
			pr.Out.URL.RawPath = ""
			pr.Out.Host = up.Host
			// The browser's cookie and origin belong to this local server,
			// not to acd. acd's WebSocket accept would reject the local
			// origin, and the check that matters happened here.
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Set("Authorization", "Bearer "+opts.APIKey)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			s.log.Warn("upstream request failed", "path", r.URL.Path, "err", err)
			http.Error(w, `{"error":{"code":"unavailable","message":"acd is unreachable"}}`, http.StatusBadGateway)
		},
	}
	return s, nil
}

// Session is the token for the one-time URL: /?t=<Session>.
func (s *Server) Session() string { return s.session }

// Handler returns the UI's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", s.api)
	mux.HandleFunc("/", s.page)
	return s.checkHost(mux)
}

// checkHost only answers requests addressed to a loopback name, so a page
// on another site cannot reach this server through DNS rebinding.
func (s *Server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	// The one-time link: trade the token for a cookie and drop it from the URL.
	if t := r.URL.Query().Get("t"); t != "" && r.URL.Path == "/" {
		if !s.validToken(t) {
			http.Error(w, "invalid session link; run acctl ui again", http.StatusForbidden)
			return
		}
		// Not Secure: the UI is plain HTTP on loopback, where browsers would
		// drop a Secure cookie. HttpOnly and SameSite=Strict still apply.
		http.SetCookie(w, &http.Cookie{ //nolint:gosec // loopback HTTP, see above
			Name: cookieName, Value: s.session, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteStrictMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' blob: data:; connect-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.Header().Set("Cache-Control", "no-store")
	s.assets.ServeHTTP(w, r)
}

func (s *Server) validToken(t string) bool {
	return subtle.ConstantTimeCompare([]byte(t), []byte(s.session)) == 1
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(cookieName)
	if err != nil || !s.validToken(c.Value) {
		writeErr(w, http.StatusForbidden, "open the link that acctl ui printed")
		return
	}
	// SameSite=Strict keeps the cookie off cross-site requests; checking the
	// Origin as well covers WebSockets and older browsers.
	if o := r.Header.Get("Origin"); o != "" && !sameOrigin(o, r.Host) {
		writeErr(w, http.StatusForbidden, "cross-origin request")
		return
	}
	if isUpgrade(r) && r.Header.Get("Origin") == "" {
		writeErr(w, http.StatusForbidden, "websocket upgrade needs an origin")
		return
	}
	s.proxy.ServeHTTP(w, r)
}

func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "http" && strings.EqualFold(u.Host, host)
}

func isUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":"permission_denied","message":"` + msg + `"}}`))
}
