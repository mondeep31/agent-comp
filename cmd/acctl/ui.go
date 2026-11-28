package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/mondeep31/agent-comp/internal/ui"
)

// serveUI runs the local watch UI until ctx is cancelled.
func serveUI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:0", "loopback address to listen on")
	noOpen := fs.Bool("no-open", false, "print the link instead of opening a browser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: acctl ui [-addr 127.0.0.1:PORT] [-no-open]")
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return fmt.Errorf("-addr: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("-addr must be a loopback address: the UI acts with your API key")
	}

	key := os.Getenv("AC_API_KEY")
	if key == "" {
		return errors.New("AC_API_KEY is not set")
	}
	base := os.Getenv("AC_URL")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	up, err := url.Parse(base)
	if err != nil || (up.Scheme != "http" && up.Scheme != "https") || up.Host == "" {
		return fmt.Errorf("AC_URL %q is not an http(s) URL", base)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s, err := ui.New(ui.Options{Upstream: up, APIKey: key, Logger: log})
	if err != nil {
		return err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", *addr)
	if err != nil {
		return err
	}
	link := fmt.Sprintf("http://%s/?t=%s", ln.Addr(), s.Session())
	fmt.Fprintf(os.Stderr, "agent-comp UI for %s\n%s\n(press Ctrl-C to stop)\n", up.Redacted(), link)
	if !*noOpen {
		if err := openBrowser(ctx, link); err != nil {
			fmt.Fprintln(os.Stderr, "could not open a browser:", err)
		}
	}

	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	return nil
}

func openBrowser(ctx context.Context, link string) error {
	var name string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		return exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", link).Start() //nolint:gosec // our own loopback link
	default:
		name = "xdg-open"
	}
	return exec.CommandContext(ctx, name, link).Start() //nolint:gosec // our own loopback link
}
