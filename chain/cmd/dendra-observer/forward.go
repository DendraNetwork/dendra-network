package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// The validator stays on the isolated chain network. Its observer writes through a
// socket shared with this process, which can contact exactly one HTTPS destination.
func forwardReports(ctx context.Context, path, target string) error {
	if path == "" || !telemetry.Destination(target) {
		return errors.New("forwarder needs a socket and a trusted endpoint")
	}
	base, err := url.Parse(strings.TrimRight(target, "/"))
	if err != nil {
		return err
	}
	socket, err := listenPrivateSocket(path)
	if err != nil {
		return errors.New("forwarder could not listen on its private socket")
	}
	defer socket.Close()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	p := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(base)
			r.Out.Header = http.Header{"Content-Type": []string{"application/json"}}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/report", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, telemetry.MaxBody)
		p.ServeHTTP(w, r)
	})
	s := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 12 * time.Second}
	go func() { <-ctx.Done(); _ = s.Close() }()
	err = s.Serve(socket)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func listenPrivateSocket(path string) (net.Listener, error) {
	listener, err := net.Listen("unix", path)
	if !errors.Is(err, syscall.EADDRINUSE) {
		return listener, err
	}
	before, stat := os.Lstat(path)
	if stat != nil || before.Mode()&os.ModeSocket == 0 {
		return nil, err
	}
	c, dial := net.DialTimeout("unix", path, 500*time.Millisecond)
	if dial == nil {
		c.Close()
		return nil, err
	}
	if !errors.Is(dial, syscall.ECONNREFUSED) {
		return nil, err
	}
	current, stat := os.Lstat(path)
	if stat != nil || !os.SameFile(before, current) {
		return nil, err
	}
	if remove := os.Remove(path); remove != nil {
		return nil, remove
	}
	return net.Listen("unix", path)
}
