//go:build linux

package modelfetch

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"golang.org/x/net/http2"
)

const (
	registry     = "https://registry.ollama.ai"
	manifestType = "application/vnd.docker.distribution.manifest.v2+json"
	configType   = "application/vnd.docker.container.image.v1+json"
	layerPrefix  = "application/vnd.ollama.image."
	indexCap     = 64 << 10
	fileCap      = 64 << 30
	timeoutEnv   = "DENDRA_MODEL_SOURCE_TIMEOUT"
	nodeDiskEnv  = "DENDRA_MODEL_NODE_DISK"

	// The installer reads these bounds from the release source.
	maxModelMirrors         = 8
	minSourceTimeoutSeconds = 1
	maxSourceTimeoutHours   = 168
)

var (
	digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	namePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

type descriptor struct {
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
	data          []byte
}

type fetcher struct {
	store, importDir string
	origins          []string
	client           *http.Client
	timeout          time.Duration
	idle             time.Duration
	progressEvery    time.Duration
	timeUsed         map[string]time.Duration
	free             func(string) (uint64, error)
	diskReserve      uint64
	volume           string
	log              io.Writer
}

// Install puts release-pinned blobs and their local index in an Ollama store.
func Install(ctx context.Context, store, importDir, mirrors, tag, weight, indexPin string, pins []string, log io.Writer) error {
	f, err := newFetcher(store, importDir, mirrors, log)
	if err != nil {
		return err
	}
	return f.install(ctx, tag, weight, indexPin, pins)
}

func newFetcher(store, importDir, mirrors string, log io.Writer) (*fetcher, error) {
	timeout := 24 * time.Hour
	if raw := os.Getenv(timeoutEnv); raw != "" {
		var err error
		timeout, err = time.ParseDuration(raw)
		if err != nil || timeout < minSourceTimeoutSeconds*time.Second || timeout > maxSourceTimeoutHours*time.Hour {
			return nil, fmt.Errorf("%s is %q; set it to a duration from %ds through %dh, or clear it for 24h", timeoutEnv, raw, minSourceTimeoutSeconds, maxSourceTimeoutHours)
		}
	}
	f := &fetcher{
		store: store, importDir: importDir, timeout: timeout, free: diskFree, log: log,
		idle: time.Minute, progressEvery: 15 * time.Second,
		volume: os.Getenv("DENDRA_MODEL_VOLUME"),
	}
	switch value := os.Getenv(nodeDiskEnv); value {
	case "", "shared":
		// Keep the reserve for callers that do not supply a disk layout.
		f.diskReserve = modelDiskReserveGiB << 30
	case "separate":
	default:
		return nil, fmt.Errorf("%s reads %q; set it to shared or separate, then rerun the model initializer", nodeDiskEnv, value)
	}
	list := strings.Fields(mirrors)
	if len(list) > maxModelMirrors {
		return nil, fmt.Errorf("DENDRA_MODEL_MIRRORS contains %d entries; set at most %d, or clear it to use the registry", len(list), maxModelMirrors)
	}
	for i, raw := range list {
		u, err := sourceURL(raw, false)
		if err != nil {
			return nil, fmt.Errorf("model mirror %d: %w", i+1, err)
		}
		f.origins = append(f.origins, strings.TrimRight(u.String(), "/"))
	}
	f.origins = append(f.origins, registry)
	f.client = wire.NetworkDownloadClient()
	return f, nil
}

func modelRedirect(first, previous, next *url.URL, requests int) error {
	if requests >= 5 || (previous.Scheme == "https" && next.Scheme != "https") {
		return errors.New("model source redirect refused")
	}
	// The public registry uses signed CDN URLs. A configured mirror gets no query or credentials.
	return checkSourceURL(next, first.Scheme == "https" && first.Host == "registry.ollama.ai")
}

func sourceLabel(origin string) string {
	switch origin {
	case "store", "import":
		return origin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil {
		return "model source"
	}
	return u.Scheme + "://" + u.Host
}

func sourceURL(raw string, allowQuery bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid model source URL")
	}
	if err := checkSourceURL(u, allowQuery); err != nil {
		return nil, err
	}
	return u, nil
}

func checkSourceURL(u *url.URL, allowQuery bool) error {
	if u.Opaque != "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		(!allowQuery && (u.RawQuery != "" || u.ForceQuery)) {
		return errors.New("use a source URL without credentials, query or fragment")
	}
	ip, parseErr := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && parseErr == nil && ip.IsLoopback()) {
		return errors.New("use HTTPS or an HTTP URL with a literal loopback address")
	}
	return nil
}

func modelPaths(tag string) (repo, version string, err error) {
	name, version, hasVersion := strings.Cut(tag, ":")
	if !hasVersion {
		version = "latest"
	}
	if !strings.Contains(name, "/") {
		name = "library/" + name
	}
	ns, family, _ := strings.Cut(name, "/")
	if !namePattern.MatchString(ns) || !namePattern.MatchString(family) || !namePattern.MatchString(version) {
		return "", "", errors.New("the pinned model tag is not namespaced as an Ollama tag")
	}
	return name, version, nil
}

func modelPins(weight string, pins []string) (map[string]bool, error) {
	want := make(map[string]bool)
	for _, pin := range pins {
		digest := "sha256:" + pin
		if !digestPattern.MatchString(pin) || want[digest] {
			return nil, errors.New("model blob pins must be distinct SHA-256 digests")
		}
		want[digest] = true
	}
	if len(want) < 2 || len(want) > 16 || !want["sha256:"+weight] {
		return nil, errors.New("the expected model and manifest blob digests are required")
	}
	return want, nil
}

func readManifest(r io.Reader, weight, indexPin string, want map[string]bool) (manifest, error) {
	var m manifest
	data, err := io.ReadAll(io.LimitReader(r, indexCap+1))
	if err != nil {
		return m, fmt.Errorf("cannot read model index: %w", err)
	}
	if len(data) > indexCap {
		return m, errors.New("model index exceeds the size limit")
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != indexPin {
		return m, fmt.Errorf("model index has sha256 %s, expected %s from the signed kit", got, indexPin)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("cannot parse model index: %w", err)
	}
	if m.SchemaVersion != 2 || m.MediaType != manifestType || m.Config.MediaType != configType {
		return m, errors.New("model index has an unsupported schema or media type")
	}
	seen := make(map[string]bool)
	model := false
	for i, d := range append([]descriptor{m.Config}, m.Layers...) {
		var cap int64 = 16 << 20
		switch d.MediaType {
		case layerPrefix + "model":
			model = d.Digest == "sha256:"+weight
			if !model {
				return m, errors.New("model layer differs from the release pin")
			}
			cap = fileCap
		case layerPrefix + "projector":
			cap = 4 << 30
		case configType:
			if i != 0 {
				return m, errors.New("config media type appears in a layer")
			}
		case layerPrefix + "template", layerPrefix + "params",
			layerPrefix + "license", layerPrefix + "system", layerPrefix + "messages":
		default:
			return m, fmt.Errorf("unsupported descriptor type for %s", d.Digest)
		}
		if !want[d.Digest] || seen[d.Digest] {
			return m, errors.New("model index has a duplicate or unpinned digest")
		}
		if d.Size <= 0 || d.Size > cap {
			return m, fmt.Errorf("invalid size for %s", d.Digest)
		}
		seen[d.Digest] = true
	}
	if !model || len(seen) != len(want) {
		return m, errors.New("model index does not contain every pinned digest in the release")
	}
	m.data = data
	return m, nil
}

func (f *fetcher) install(ctx context.Context, tag, weight, indexPin string, pins []string) error {
	if !digestPattern.MatchString(indexPin) {
		return fmt.Errorf("%s: the signed kit has model index pin %q; install a kit with the tag's 64-digit lowercase SHA-256 pin", tag, indexPin)
	}
	want, err := modelPins(weight, pins)
	if err != nil {
		return err
	}
	repo, version, err := modelPaths(tag)
	if err != nil {
		return err
	}
	if f.importDir != "" {
		store, err := os.Stat(f.store)
		if err != nil {
			return fmt.Errorf("cannot read the model store: %w", err)
		}
		source, err := os.Stat(f.importDir)
		if err != nil {
			fmt.Fprintln(f.log, ImportUnavailable(f.importDir, err))
			f.importDir = ""
		} else if os.SameFile(store, source) {
			return errors.New("the import folder and the model store are the same folder")
		}
	}
	indexPath := filepath.Join("models/manifests/registry.ollama.ai", repo, version)
	path := filepath.Join(f.store, indexPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(f.store, "models/blobs"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(f.store, downloadDir), 0o700); err != nil {
		return err
	}
	lock, err := regularOpen(filepath.Join(f.store, "models/.dendra-fetch.lock"), syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return fmt.Errorf("cannot open model store lock: %w", err)
	}
	defer lock.Close()
	if err := f.lockStore(ctx, lock); err != nil {
		return fmt.Errorf("cannot lock model store: %w", err)
	}

	f.timeUsed = make(map[string]time.Duration)
	sources := append([]string{"store"}, f.sources()...)
	var failures []error
	for _, origin := range sources {
		attempt, cancel := f.sourceAttempt(ctx, origin)
		route := "/v2/" + repo + "/manifests/" + version
		m, err := f.index(attempt, origin, indexPath, route, weight, indexPin, want)
		if f.retrySource(attempt, origin, "model index "+tag, err) {
			m, err = f.index(attempt, origin, indexPath, route, weight, indexPin, want)
		}
		cancel()
		if err == nil {
			if err := f.fetchAll(ctx, repo, m); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return f.exhausted(tag, err)
			}
			if origin != "store" {
				return writeManifest(path, m)
			}
			return nil
		}
		if origin != "store" || !errors.Is(err, os.ErrNotExist) {
			failure := fmt.Errorf("model index %s from %s refused: %w", tag, sourceLabel(origin), err)
			fmt.Fprintln(f.log, failure)
			failures = append(failures, failure)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return f.exhausted(tag, errors.Join(failures...))
}

func (f *fetcher) exhausted(tag string, cause error) error {
	gesture := "After addressing the refusals, run " + hostcmd.Reinstall("--yes") + ". It downloads again, or takes a manual import"
	if errors.Is(cause, context.DeadlineExceeded) {
		gesture = fmt.Sprintf("Increase %s in the .env if the transfer needs more time. %s", timeoutEnv, gesture)
	}
	err := fmt.Errorf("%s: every source failed to supply the pinned model files with %s per source (%s). %s", tag, f.timeout, timeoutEnv, gesture)
	return errors.Join(err, cause)
}

// ImportUnavailable names the configured path and how to continue without it.
func ImportUnavailable(dir string, err error) error {
	return fmt.Errorf("model import folder %q is unavailable: %w. Reconnect it and rerun the installer, or set DENDRA_MODEL_IMPORT= in the .env", dir, err)
}

// On a CPU-only kit, the embedder and judge initializers share the engine store.
func (f *fetcher) lockStore(ctx context.Context, lock *os.File) error {
	retry := time.NewTicker(100 * time.Millisecond)
	defer retry.Stop()
	waiting := false
	for ctx.Err() == nil {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		if !waiting && errors.Is(err, syscall.EWOULDBLOCK) {
			fmt.Fprintln(f.log, "waiting for the model store lock held by another initializer")
			waiting = true
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	return ctx.Err()
}

func (f *fetcher) sourceAttempt(ctx context.Context, origin string) (context.Context, func()) {
	started := time.Now()
	attempt, cancel := context.WithTimeout(ctx, f.timeout-f.timeUsed[origin])
	return attempt, func() {
		cancel()
		f.timeUsed[origin] += time.Since(started)
	}
}

func (f *fetcher) retrySource(attempt context.Context, origin, name string, err error) bool {
	if len(f.origins) != 1 || origin != f.origins[0] || !errors.Is(err, errInterruptedSource) || attempt.Err() != nil {
		return false
	}
	const delay = time.Second
	fmt.Fprintf(f.log, "%s from %s interrupted; retrying in %s\n", name, sourceLabel(origin), delay)
	select {
	case <-attempt.Done():
		return false
	case <-time.After(delay):
		return attempt.Err() == nil
	}
}

func (f *fetcher) sources() []string {
	if f.importDir != "" {
		return append([]string{"import"}, f.origins...)
	}
	return f.origins
}

func (f *fetcher) index(ctx context.Context, origin, localPath, route, weight, indexPin string, want map[string]bool) (manifest, error) {
	if err := ctx.Err(); err != nil {
		return manifest{}, err
	}
	switch origin {
	case "store", "import":
		root := f.store
		if origin == "import" {
			root = f.importDir
		}
		file, err := openImport(root, localPath)
		if err != nil {
			return manifest{}, err
		}
		defer file.Close()
		return readManifest(contextReader{ctx, file}, weight, indexPin, want)
	default:
		resp, err := f.request(ctx, origin+route, "", manifestType)
		if err != nil {
			return manifest{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return manifest{}, sourceHTTPError(resp.StatusCode, "HTTP status 200")
		}
		return readManifest(resp.Body, weight, indexPin, want)
	}
}

func sourceHTTPError(status int, expected string) error {
	return fmt.Errorf("HTTP status %d. Expected %s. Verify the source is serving the pinned files and check the model mirror or registry", status, expected)
}

func writeManifest(path string, m manifest) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dendra-manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(m.data)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// modelResponse follows only the redirects allowed for a pinned, anonymous download.
func (f *fetcher) modelResponse(ctx context.Context, address, byteRange, accept string) (*http.Response, error) {
	var first *url.URL
	for requests := 1; ; requests++ {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, errors.New("cannot construct model source request")
		}
		if first == nil {
			first = r.URL
		}
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		resp, err := f.client.Do(r)
		if err != nil {
			// net/http parses Location before calling CheckRedirect and includes its contents in the error.
			var requestErr *url.Error
			if errors.As(err, &requestErr) && strings.HasPrefix(requestErr.Err.Error(), "failed to parse Location header") {
				return nil, errors.New("invalid model source redirect location")
			}
			return nil, sourceNetworkError(err, errors.New("model source network exchange failed"))
		}
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return resp, nil
		}
		if resp.Header.Get("Location") == "" {
			return resp, nil
		}
		next, err := resp.Location()
		resp.Body.Close()
		if err != nil {
			return nil, errors.New("invalid model source redirect location")
		}
		if err := modelRedirect(first, r.URL, next, requests); err != nil {
			return nil, err
		}
		address = next.String()
	}
}

func (f *fetcher) request(ctx context.Context, address, byteRange, accept string) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	resp, err := f.modelResponse(ctx, address, byteRange, accept)
	if err != nil {
		cancel(nil)
		return nil, err
	}
	body := &sourceBody{
		ReadCloser: resp.Body, ctx: ctx, cancel: cancel, started: time.Now(),
		idleError: fmt.Errorf("no response data for %s", f.idle),
	}
	go body.watch(f.idle)
	resp.Body = body
	return resp, nil
}

var errInterruptedSource = errors.New("model source connection interrupted")

// goAwayText opens the message of a server GOAWAY that closed the connection. The x/net error type is
// deprecated and the standard library's bundled transport returns an unexported twin, so the message
// is the one surface both share.
const goAwayText = "http2: server sent GOAWAY and closed the connection"

func isGoAway(err error) bool {
	return strings.Contains(err.Error(), goAwayText)
}

// Network errors can include the request URL or text supplied by a remote peer.
func sourceNetworkError(err, fallback error) error {
	if err == nil || err == io.EOF {
		return err
	}
	var proxyStatus wire.DownloadProxyStatusError
	if errors.As(err, &proxyStatus) {
		return proxyStatus
	}
	for _, safe := range []error{wire.ErrDownloadProxy, wire.ErrClearRemote, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	var authority x509.UnknownAuthorityError
	if errors.As(err, &authority) {
		return errors.New("TLS certificate signed by unknown authority. Expected a certificate from a trusted CA. Use a mirror with a trusted certificate or trust the issuing CA in the container")
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return errors.New("DNS lookup returned no such host. Verify the source hostname and check DNS for the container so it can resolve the model source")
	}
	var stream http2.StreamError
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed) ||
		errors.As(err, &stream) || isGoAway(err) {
		return errInterruptedSource
	}
	return fallback
}

type sourceBody struct {
	io.ReadCloser
	ctx       context.Context
	cancel    context.CancelCauseFunc
	started   time.Time
	lastRead  atomic.Int64
	idleError error
}

func (b *sourceBody) watch(idle time.Duration) {
	timer := time.NewTimer(idle)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-timer.C:
			lastRead := time.Duration(b.lastRead.Load())
			sinceRead := time.Since(b.started) - lastRead
			if sinceRead >= idle {
				b.cancel(b.idleError)
				return
			}
			timer.Reset(idle - sinceRead%idle)
		}
	}
}

func (b *sourceBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if n > 0 {
		b.lastRead.Store(int64(time.Since(b.started)))
	}
	if context.Cause(b.ctx) == b.idleError {
		return n, b.idleError
	}
	return n, sourceNetworkError(err, errInterruptedSource)
}

func (b *sourceBody) Close() error {
	b.cancel(nil)
	return b.ReadCloser.Close()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func regularFile(fd int, path string) (*os.File, error) {
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = errors.New("path is not a regular file")
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func regularOpen(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return regularFile(fd, path)
}

func openImport(root, relative string) (*os.File, error) {
	if !filepath.IsAbs(root) || !filepath.IsLocal(relative) || relative != filepath.Clean(relative) {
		return nil, errors.New("model path escapes the import folder")
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	path := strings.TrimPrefix(filepath.Join(root, relative), "/")
	parts := strings.Split(path, "/")
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, err := syscall.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: relative, Err: err}
		}
		fd = next
	}
	return regularFile(fd, relative)
}

func diskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	if st.Bsize <= 0 || st.Bavail > ^uint64(0)/uint64(st.Bsize) {
		return 0, errors.New("free space could not be calculated")
	}
	return st.Bavail * uint64(st.Bsize), nil
}
