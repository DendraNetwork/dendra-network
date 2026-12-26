//go:build linux

package modelfetch

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestModelRequestRedirectLimit(t *testing.T) {
	f := sample(t)
	requests := 0
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		requests++
		if requests == 6 {
			return reply(r, 200, ""), nil
		}
		resp := reply(r, 302, "")
		resp.Header.Set("Location", fmt.Sprintf("/hop/%d", requests))
		return resp, nil
	})
	resp, err := d.request(context.Background(), registry+"/start", "", "")
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || requests != 5 {
		t.Fatalf("redirect limit: requests=%d error=%v", requests, err)
	}
}

func TestModelFetcherKeepsWireRedirectPolicy(t *testing.T) {
	d, err := newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/start" {
			t.Fatal("wire client followed the redirect")
		}
		resp := reply(r, 302, "redirect")
		resp.Header.Set("Location", "/next")
		return resp, nil
	})
	req, err := http.NewRequest(http.MethodGet, registry+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("wire client returned %d for a redirect", resp.StatusCode)
	}
}

func TestRegularOpenRefusesPartialSymlink(t *testing.T) {
	dir := t.TempDir()
	target := writeSampleFile(t, dir, "outside", "untouched")
	part := filepath.Join(dir, "partial")
	if err := os.Symlink(target, part); err != nil {
		t.Fatal(err)
	}
	if file, err := regularOpen(part, os.O_RDWR); err == nil {
		file.Close()
		t.Fatal("opened a partial through a symlink")
	}
}

func TestModelSourceMessagesHidePaths(t *testing.T) {
	f := sample(t)
	const token = "path-capability"
	for _, mode := range []string{"refused index", "progress and refused blob", "malformed location"} {
		t.Run(mode, func(t *testing.T) {
			d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "registry.ollama.ai" {
					return reply(r, 503, ""), nil
				}
				switch mode {
				case "refused index":
					return reply(r, 503, ""), nil
				case "malformed location":
					resp := reply(r, 302, "")
					resp.Header.Set("Location", "https://cdn.example/%zz?cap="+token)
					return resp, nil
				default:
					body := f.body(r)
					if strings.HasSuffix(r.URL.Path, f.pins[0]) {
						body = "corrupt"
					}
					return reply(r, 200, body), nil
				}
			})
			d.origins = []string{"https://first.example/" + token, registry}
			err := f.install(d)
			if err == nil || strings.Contains(log.String()+err.Error(), token) ||
				!strings.Contains(log.String(), "https://first.example") {
				t.Fatalf("source diagnostics: error=%v log=%s", err, log)
			}
			if mode == "progress and refused blob" &&
				(!strings.Contains(log.String(), "from https://first.example: 0 of 7 bytes") ||
					!strings.Contains(log.String(), "from https://first.example refused:")) {
				t.Fatalf("missing progress or refusal: %s", log)
			}
		})
	}
}

func TestModelSourceFailureGivesCauseAndRemedy(t *testing.T) {
	for _, test := range []struct {
		name, reading, gesture string
		cause                  error
		status                 int
	}{
		{name: "certificate", reading: "certificate signed by unknown authority", gesture: "trust the issuing CA", cause: x509.UnknownAuthorityError{}},
		{name: "dns", reading: "no such host", gesture: "check DNS", cause: &net.DNSError{Err: "no such host", Name: "no-such-host.invalid", IsNotFound: true}},
		{name: "proxy authentication", reading: "HTTP status 407", gesture: "check proxy authentication", cause: wire.DownloadProxyStatusError{StatusCode: http.StatusProxyAuthRequired}},
		{name: "proxy gateway", reading: "HTTP status 502", gesture: "check that the proxy can reach the model source", cause: wire.DownloadProxyStatusError{StatusCode: http.StatusBadGateway}},
		{name: "upstream", reading: "HTTP status 502", gesture: "check the model mirror or registry", status: http.StatusBadGateway},
	} {
		for _, stage := range []string{"index", "blob"} {
			t.Run(test.name+"/"+stage, func(t *testing.T) {
				f := sample(t)
				d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
					if stage == "blob" && strings.Contains(r.URL.Path, "/manifests/") {
						return reply(r, http.StatusOK, f.index), nil
					}
					if test.status != 0 {
						return reply(r, test.status, "untrusted-response-text"), nil
					}
					return nil, test.cause
				})
				d.origins = []string{"https://no-such-host.invalid/private-route"}
				err := f.install(d)
				for _, message := range []string{fmt.Sprint(err), log.String()} {
					if !strings.Contains(message, test.reading) || !strings.Contains(message, test.gesture) ||
						strings.Contains(message, "private-route") || strings.Contains(message, "untrusted-response-text") ||
						(test.reading == "HTTP status 502" && strings.Contains(message, "tunnel")) ||
						(errors.Is(test.cause, wire.ErrDownloadProxy) && (!strings.Contains(message, "HTTPS_PROXY") || !strings.Contains(message, "NO_PROXY"))) {
						t.Errorf("unexpected source diagnosis: %s", message)
					}
				}
			})
		}
	}
}

func TestSharedDiskAtGovernedReplayCapacity(t *testing.T) {
	const gib = 1 << 30
	t.Setenv("DENDRA_MODEL_NODE_DISK", "shared")
	t.Setenv("DENDRA_MODEL_VOLUME", "dendra-mainnet-ollama-models")
	d, err := newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d.free = func(string) (uint64, error) { return 22 * gib, nil }
	err = d.space("/engine-models/.dendra-downloads/sample.part", 5*gib)
	if !errors.Is(err, errModelSpace) {
		t.Fatalf("shared disk with 22 GiB free and a 5 GiB blob: %v", err)
	}
	for _, want := range []string{"need 26843545600", "have 23622320128", "Docker volume dendra-mainnet-ollama-models", "install.sh --network mainnet --yes` to download again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("shared disk refusal lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "/engine-models") {
		t.Errorf("shared disk refusal names the container mount: %v", err)
	}
}

func TestModelDownloadLeavesDiskReserve(t *testing.T) {
	const reserve = 20 << 30
	t.Setenv(nodeDiskEnv, "")
	d, err := newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, free := range []uint64{1000, reserve + 999, reserve + 1000} {
		d.free = func(string) (uint64, error) { return free, nil }
		err := d.space(d.store, 1000)
		if (err == nil) != (free == reserve+1000) {
			t.Errorf("space with %d bytes free: %v", free, err)
		}
	}
}

func TestModelDownloadFitsInstallerDiskBudget(t *testing.T) {
	const gib = 1 << 30
	t.Setenv("DENDRA_MODEL_NODE_DISK", "separate")
	dir := t.TempDir()
	d, err := newFetcher(dir, "", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "part")
	d.free = func(string) (uint64, error) { return 15 * gib, nil }
	if err := d.space(part, 8*gib); err != nil {
		t.Errorf("entry model on a disk with 15 GiB free: %v", err)
	}

	t.Setenv("DENDRA_MODEL_NODE_DISK", "shared")
	d, err = newFetcher(dir, "", "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d.free = func(string) (uint64, error) { return 15 * gib, nil }
	err = d.space(part, 8*gib)
	if !errors.Is(err, errModelSpace) ||
		!strings.Contains(err.Error(), "have 16106127360") ||
		!strings.Contains(err.Error(), "need 30064771072") ||
		!strings.Contains(err.Error(), "21474836480") ||
		!strings.Contains(err.Error(), "Free space") ||
		!strings.Contains(err.Error(), "install.sh --network mainnet --yes` to download again") {
		t.Errorf("shared disk refusal: %v", err)
	}

	t.Setenv("DENDRA_MODEL_NODE_DISK", "unknown")
	if _, err := newFetcher(dir, "", "", io.Discard); err == nil {
		t.Error("unrecognized node disk setting was accepted")
	}
}

func TestModelDownloadReclaimsPartial(t *testing.T) {
	for _, mode := range []string{
		"removed", "throttled", "range ignored", "removed with space",
		"dead with space", "unavailable with space", "unreachable with space", "corrupt prefix", "interrupted with space",
	} {
		t.Run(mode, func(t *testing.T) {
			f := sample(t)
			digest := "sha256:" + f.pins[0]
			body := f.files[digest]
			var ranges []string
			d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "first.example" {
					switch mode {
					case "interrupted with space":
						resp := reply(r, http.StatusOK, body)
						resp.Body = errorAtEOF{strings.NewReader(body[:4]), io.ErrUnexpectedEOF}
						return resp, nil
					case "throttled":
						return reply(r, 429, ""), nil
					case "dead with space":
						return reply(r, 404, ""), nil
					case "unavailable with space":
						return reply(r, 503, ""), nil
					case "unreachable with space":
						return nil, errors.New("connection failed")
					}
				}
				if !strings.HasSuffix(r.URL.Path, digest) {
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				ranges = append(ranges, r.Header.Get("Range"))
				if mode != "range ignored" && r.Header.Get("Range") == "bytes=4-" {
					resp := reply(r, 206, body[4:])
					resp.Header.Set("Content-Range", "bytes 4-6/7")
					return resp, nil
				}
				return reply(r, 200, body), nil
			})
			if strings.HasPrefix(mode, "removed") {
				d.origins = d.origins[1:]
			}
			if mode == "corrupt prefix" {
				d.origins = []string{registry}
			}
			part := d.partial(f.pins[0], "https://first.example")
			prefix := body[:4]
			if mode == "corrupt prefix" {
				prefix = "xxxx"
			}
			writeSampleFile(t, d.store, filepath.Join(downloadDir, filepath.Base(part)), prefix)
			// The measurement follows the space used by the partial, including a move or truncation.
			d.free = func(string) (uint64, error) {
				entries, err := os.ReadDir(filepath.Dir(part))
				if err != nil {
					return 0, err
				}
				free := uint64(8)
				if strings.HasSuffix(mode, "with space") {
					free += 4
				}
				for _, entry := range entries {
					info, err := entry.Info()
					if err != nil {
						return 0, err
					}
					free -= uint64(info.Size())
				}
				return free, nil
			}
			d.timeUsed = make(map[string]time.Duration)
			desc := descriptor{Digest: digest, Size: int64(len(body))}
			if err := os.MkdirAll(filepath.Join(d.store, "models/blobs"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := d.fetchBlob(context.Background(), "library/sample", desc); err != nil {
				t.Fatal(err)
			}
			if len(ranges) == 0 || ranges[0] != "bytes=4-" {
				t.Fatalf("partial did not carry over: %q", ranges)
			}
			if mode == "corrupt prefix" && (len(ranges) != 2 || ranges[1] != "") {
				t.Fatalf("unverified prefix did not trigger a full transfer: %q", ranges)
			}
			if err := verifyFile(context.Background(), filepath.Join(d.store, "models/blobs", blobName(desc)), desc); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestModelDownloadRetriesOneInterruptedSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			readErr error
			recover bool
			headers bool
		}{
			{io.ErrUnexpectedEOF, true, false},
			{errors.New("stream reset"), true, false},
			{io.ErrUnexpectedEOF, false, false},
			{io.EOF, true, true},
		} {
			f := sample(t)
			var attempts []time.Time
			d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				body := f.body(r)
				if !strings.HasSuffix(r.URL.Path, f.pins[0]) {
					return reply(r, 200, body), nil
				}
				attempts = append(attempts, time.Now())
				if len(attempts) == 1 || !tc.recover {
					if tc.headers {
						return nil, tc.readErr
					}
					resp := reply(r, 200, body)
					resp.Body = errorAtEOF{strings.NewReader(body[:4]), tc.readErr}
					return resp, nil
				}
				if tc.headers {
					if r.Header.Get("Range") != "" {
						t.Fatal("retry after a header cut must start at the beginning")
					}
					return reply(r, 200, body), nil
				}
				if r.Header.Get("Range") != "bytes=4-" {
					t.Fatalf("retry range is %q", r.Header.Get("Range"))
				}
				resp := reply(r, 206, body[4:])
				resp.Header.Set("Content-Range", "bytes 4-6/7")
				return resp, nil
			})
			d.origins = []string{registry}
			err := f.install(d)
			if (err == nil) != tc.recover || len(attempts) != 2 || attempts[1].Sub(attempts[0]) != time.Second {
				t.Fatalf("cut=%v recover=%v attempts=%v error=%v", tc.readErr, tc.recover, attempts, err)
			}
		}
	})
}

func TestModelDownloadDefaultIdleTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, _ := sample(t).downloader(t, func(r *http.Request) (*http.Response, error) {
			resp := reply(r, 200, "")
			resp.Body = &stallBody{strings.NewReader("a"), r.Context()}
			return resp, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 61*time.Second)
		defer cancel()
		resp, err := d.request(ctx, registry+"/blob", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		start := time.Now()
		_, err = io.ReadAll(resp.Body)
		if time.Since(start) != time.Minute || err == nil || err.Error() != "no response data for 1m0s" {
			t.Fatalf("idle stopped after %v: %v", time.Since(start), err)
		}
	})
}

func TestModelDownloadDefaultProgressTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := sample(t)
		start := time.Now()
		d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
			resp := reply(r, 200, f.body(r))
			if strings.HasSuffix(r.URL.Path, f.pins[0]) {
				resp.Body = &clockedModelBody{strings.NewReader(f.body(r))}
			}
			return resp, nil
		})
		if err := f.install(d); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 21*time.Second || !strings.Contains(log.String(), "3 of 7 bytes") ||
			strings.Contains(log.String(), "2 of 7 bytes") {
			t.Fatalf("progress after %v: %s", time.Since(start), log)
		}
	})
}

type clockedModelBody struct{ *strings.Reader }

func (b *clockedModelBody) Read(buf []byte) (int, error) {
	if b.Len() > 0 && b.Len() >= 5 {
		time.Sleep(7 * time.Second)
	}
	return b.Reader.Read(buf[:1])
}

func (*clockedModelBody) Close() error { return nil }

type lockWaitLog struct{ waiting chan struct{} }

func (l lockWaitLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("waiting for the model store lock")) {
		close(l.waiting)
	}
	return len(p), nil
}

func TestModelInitializersExcludeEachOther(t *testing.T) {
	f := sample(t)
	inside, release, contacted := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, f.pins[0]) {
			close(inside)
			<-release
		}
		return reply(r, 200, f.body(r)), nil
	})
	waiting := make(chan struct{})
	b, err := newFetcher(a.store, "", "", lockWaitLog{waiting})
	if err != nil {
		t.Fatal(err)
	}
	b.free = a.free
	b.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		select {
		case <-contacted:
		default:
			close(contacted)
		}
		return nil, errors.New("the first initializer should have installed the pinned files")
	})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- f.install(a) }()
	select {
	case <-inside:
	case err := <-first:
		t.Fatalf("first initializer finished before transfer: %v", err)
	}
	go func() { second <- f.install(b) }()
	select {
	case <-waiting:
	case <-contacted:
		t.Error("second initializer contacted a source while the first owned the store")
	case <-time.After(5 * time.Second):
		t.Error("second initializer did not reach the store lock")
	}
	close(release)
	if err := <-first; err != nil {
		t.Error(err)
	}
	if err := <-second; err != nil {
		t.Error(err)
	}
}
