//go:build linux

package minerapp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

//go:embed ui/*
var assets embed.FS
var dashboard = template.Must(template.New("index.html").Funcs(template.FuncMap{
	"isAmount": func(s string) bool { return strings.HasSuffix(s, " DNDR") },
	"watts":    watts, "gb": gb, "unit": unit, "shown": shown, "amount": amount,
	"split":    split,
	"services": func() []string { return []string{"miner", "node", "ollama", "ollama-cpu"} },
}).ParseFS(assets, "ui/index.html"))

// split prints an amount. A zero beside unnamed pay to a shared wallet would
// say that the card earned nothing, which the chain does not say.
func split(own, apart string) string {
	if own == "0" && apart != "" && apart != "0" {
		return "Not split by card"
	}
	return amount(own)
}

type budget struct {
	mu     sync.Mutex
	tokens float64
	at     time.Time
}

func (b *budget) allow(burst int, period time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens = min(float64(burst), b.tokens+now.Sub(b.at).Seconds()*float64(burst)/period.Seconds())
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type server struct {
	install                          installation
	host, advertised, access, secret string
	auth                             sync.Mutex
	ticket                           string
	reads, posts, stops, logins      budget
	rejected                         budget
	workers                          chan struct{}
	alertMu                          sync.Mutex
	alertFailed                      atomic.Bool
	alertNext                        int
}

func random() string { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func atomicFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".app-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(mode); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func (s *server) rotate() error {
	key := random()
	if err := atomicFile(filepath.Join(s.access, "access-token"), []byte(key+"\n"), 0600); err != nil {
		return err
	}
	s.ticket = key
	return nil
}
func (s *server) mac(msg string) string {
	h := hmac.New(sha256.New, []byte(s.secret))
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}
func equal(a, b string) bool {
	return len(a) > 0 && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
func allowedIP(ip netip.Addr) bool { ip = ip.Unmap(); return ip.IsLoopback() || ip.IsPrivate() }
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	peer, e := netip.ParseAddrPort(r.RemoteAddr)
	if e != nil || !allowedIP(peer.Addr()) || (r.Host != s.host && (s.advertised == "" || r.Host != s.advertised)) {
		http.Error(w, "Local access only.", http.StatusForbidden)
		return
	}
	if r.Method == "POST" {
		s.post(w, r)
		return
	}
	if r.Method != "GET" {
		http.Error(w, "Method unavailable.", http.StatusMethodNotAllowed)
		return
	}
	if !s.reads.allow(90, time.Minute) {
		http.Error(w, "Try again shortly.", http.StatusTooManyRequests)
		return
	}
	switch r.URL.Path {
	case "/app.js", "/app.css":
		name := r.URL.Path[1:]
		typ := "text/javascript"
		if name == "app.css" {
			typ = "text/css"
		}
		w.Header().Set("Content-Type", typ+"; charset=utf-8")
		b, _ := assets.ReadFile("ui/" + name)
		w.Write(b)
		return
	case "/notice":
		s.noticeReply(w)
		return
	case "/":
	default:
		http.NotFound(w, r)
		return
	}
	select {
	case s.workers <- struct{}{}:
		defer func() { <-s.workers }()
	default:
		http.Error(w, "Miner readings are busy.", http.StatusTooManyRequests)
		return
	}
	slot := 0
	var err error
	q := r.URL.Query()
	if q.Has("slot") {
		slot, err = strconv.Atoi(q.Get("slot"))
	}
	if err != nil || slot < 0 || slot >= 64 {
		http.Error(w, "Unknown slot.", 400)
		return
	}
	view := q.Get("view")
	switch view {
	case "":
		view = "rig"
		if q.Has("slot") {
			view = "status"
		}
	case "rig", "status", "earnings", "stake", "updates", "logs":
	default:
		http.NotFound(w, r)
		return
	}
	svc := q.Get("service")
	if svc == "" {
		svc = "miner"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 22*time.Second)
	defer cancel()
	var p page
	switch view {
	case "rig":
		p = s.install.rigView(ctx)
	case "status":
		p = s.install.readSlot(ctx, slot, false)
	default:
		p = s.install.view(ctx, slot, view, svc, q.Get("height"), q.Get("job"), nil)
	}
	p.Lookup = q.Has("height") || q.Has("job")
	if view == "logs" {
		p.filterLog(q.Get("filter"))
		p.Locked = !s.unlocked(r)
		for k := range p.Log {
			if p.Locked {
				p.Log[k].Raw = ""
				if p.Log[k].Why == "" {
					p.Log[k].Why = "Service message."
				}
			}
		}
	}
	if view == "rig" || view == "status" {
		p.Notice = status.Notice(filepath.Join(s.install.root, "app-public"))
		alerts := s.alertSource()
		p.AlertsOn, p.AlertsInKit, p.AlertIssue = alerts.dest != "", alerts.kit, alerts.issue
		p.AlertFailed = p.AlertsOn && s.alertFailed.Load()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboard.Execute(w, p)
}

type request struct {
	Token, Verb, CID, Name, Amount string
	Slot                           *int
	Confirm                        bool
	AlertURL                       *string
}

// unlocked says that the page holds both halves of a session.
func (s *server) unlocked(r *http.Request) bool {
	cookie, err := r.Cookie("__Host-dendra")
	return err == nil && len(cookie.Value) == 64 && equal(s.mac(cookie.Value), r.Header.Get("X-Dendra-Tab"))
}

func (s *server) post(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "https://"+r.Host || r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" {
		http.Error(w, "Request origin or format refused.", http.StatusForbidden)
		return
	}
	if r.URL.Path != "/session" && r.URL.Path != "/action" {
		http.NotFound(w, r)
		return
	}
	var input request
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil {
		http.Error(w, "Request too large.", http.StatusRequestEntityTooLarge)
		return
	}
	if json.Unmarshal(b, &input) != nil {
		http.Error(w, "Invalid request.", 400)
		return
	}
	if r.URL.Path == "/session" {
		if !s.logins.allow(8, time.Minute) {
			http.Error(w, "Try again shortly.", http.StatusTooManyRequests)
			return
		}
		s.auth.Lock()
		defer s.auth.Unlock()
		if !equal(input.Token, s.ticket) {
			http.Error(w, "Access token refused.", http.StatusForbidden)
			return
		}
		if err = s.rotate(); err != nil {
			http.Error(w, "Token file unavailable.", http.StatusServiceUnavailable)
			return
		}
		cookie := random()
		http.SetCookie(w, &http.Cookie{Name: "__Host-dendra", Value: cookie, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, s.mac(cookie))
		return
	}
	if !s.unlocked(r) || !input.Confirm {
		if !s.rejected.allow(30, time.Minute) {
			http.Error(w, "Try again shortly.", http.StatusTooManyRequests)
			return
		}
		http.Error(w, "Unlock and confirm the action.", http.StatusForbidden)
		return
	}
	limit := &s.posts
	if stopAction(input.Verb) {
		limit = &s.stops
	}
	if !limit.allow(12, time.Minute) {
		http.Error(w, "Try again shortly.", http.StatusTooManyRequests)
		return
	}
	defer s.install.monitor.invalidate()
	var result string
	if input.Verb == "set-alerts" {
		result, err = s.setAlerts(input.AlertURL)
	} else {
		if input.Slot == nil {
			http.Error(w, "Select a slot.", 400)
			return
		}
		result, err = s.install.actAmount(context.WithoutCancel(r.Context()), *input.Slot, input.CID, input.Name, input.Verb, input.Amount)
	}
	if err != nil {
		http.Error(w, sentence(err), http.StatusConflict)
		return
	}
	if result != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, result)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func localIP() (netip.Addr, error) {
	// Prefer a default-route interface over Docker bridges and virtual adapters.
	route, _ := os.ReadFile("/proc/net/route")
	primary := ""
	for ln := range strings.SplitSeq(string(route), "\n") {
		f := strings.Fields(ln)
		if len(f) > 2 && f[1] == "00000000" {
			primary = f[0]
			break
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, err
	}
	best := netip.MustParseAddr("127.0.0.1")
	for _, in := range ifaces {
		if in.Flags&net.FlagUp == 0 || in.Flags&net.FlagLoopback != 0 || strings.HasPrefix(in.Name, "docker") || strings.HasPrefix(in.Name, "br-") || strings.HasPrefix(in.Name, "veth") {
			continue
		}
		addrs, _ := in.Addrs()
		for _, a := range addrs {
			p, e := netip.ParsePrefix(a.String())
			if e == nil && p.Addr().IsPrivate() {
				if in.Name == primary && p.Addr().Is4() {
					return p.Addr(), nil
				}
				if best.IsLoopback() || !best.Is4() {
					best = p.Addr()
				}
			}
		}
	}
	return best, nil
}
func certificate(dir string, ip, alias netip.Addr) (tls.Certificate, error) {
	path := filepath.Join(dir, "https.pem")
	if raw, err := os.ReadFile(path); err == nil {
		if cert, err := tls.X509KeyPair(raw, raw); err == nil && cert.Leaf.VerifyHostname(ip.String()) == nil && cert.Leaf.VerifyHostname(alias.String()) == nil && time.Until(cert.Leaf.NotAfter) > 24*time.Hour {
			return cert, nil
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Dendra miner"}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0), IPAddresses: []net.IP{net.IP(ip.AsSlice()), net.IP(alias.AsSlice())}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	priv, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	raw := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: priv})...)
	if err = atomicFile(path, raw, 0600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(raw, raw)
}

// Serve starts only after the listener, TLS identity and local access file are ready.
func Serve(root, listen string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	addr, err := localIP()
	if listen != "" {
		addr, err = netip.ParseAddr(listen)
	}
	if err != nil || !allowedIP(addr) {
		return errors.New("choose a private interface address")
	}
	access := filepath.Join(root, "app")
	if err = os.MkdirAll(access, 0700); err != nil {
		return err
	}
	alias := addr
	if raw := settings(filepath.Join(root, ".env"))["DENDRA_APP_LAN"]; raw != "" {
		a, e := netip.ParseAddr(raw)
		if e != nil || !a.IsPrivate() {
			return errors.New("invalid private LAN address")
		}
		alias = a
	}
	cert, err := certificate(access, addr, alias)
	if err != nil {
		return err
	}
	host := net.JoinHostPort(addr.String(), "47860")
	ln, err := net.Listen("tcp", host)
	if err != nil {
		return err
	}
	defer ln.Close()
	s := &server{install: installation{root: root, run: docker}, host: host, advertised: net.JoinHostPort(alias.String(), "47860"), secret: random(), access: access, workers: make(chan struct{}, 3)}
	s.install.monitor.ttl = 10 * time.Second
	if err = s.rotate(); err != nil {
		return err
	}
	if err = atomicFile(filepath.Join(root, "app-public", "local-url"), []byte("https://"+host+"\n"), 0644); err != nil {
		return err
	}
	if err = atomicFile(filepath.Join(root, "app-public", "url"), []byte("https://"+s.advertised+"\n"), 0644); err != nil {
		return err
	}
	finger := sha256.Sum256(cert.Certificate[0])
	if err = atomicFile(filepath.Join(access, "fingerprint"), []byte(fmt.Sprintf("%X\n", finger)), 0644); err != nil {
		return err
	}
	srv := http.Server{Handler: s, ReadTimeout: 6 * time.Second, ReadHeaderTimeout: 4 * time.Second, WriteTimeout: 55 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}}
	// An unattended update can replace the executable as the installing user.
	// The service manager reopens the replacement without an elevated cron command.
	running, err := os.Stat("/proc/self/exe")
	if err != nil {
		return err
	}
	st := running.Sys().(*syscall.Stat_t)
	if err := atomicFile(filepath.Join(access, "started"), []byte(fmt.Sprintf("%d:%d\n", st.Dev, st.Ino)), 0600); err != nil {
		return err
	}
	lanSetting := settings(filepath.Join(root, ".env"))["DENDRA_APP_LAN"]
	installed, e := os.Stat(filepath.Join(access, "dendra-miner"))
	managed := e == nil && os.SameFile(running, installed)
	done := make(chan struct{})
	defer close(done)
	go s.watchAlerts(done)
	go s.watchNotices(done)
	s.install.history.load(access)
	go s.install.watchIncome(done)
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				next, e := os.Stat(filepath.Join(access, "dendra-miner"))
				changed := (e == nil && !os.SameFile(running, next)) || (managed && os.IsNotExist(e))
				if listen == "" {
					current, err := localIP()
					changed = changed || (err == nil && current != addr)
				}
				if changed || settings(filepath.Join(root, ".env"))["DENDRA_APP_LAN"] != lanSetting || time.Until(cert.Leaf.NotAfter) < 24*time.Hour {
					_ = srv.Close()
					return
				}
			}
		}
	}()
	return srv.ServeTLS(ln, "", "")
}
