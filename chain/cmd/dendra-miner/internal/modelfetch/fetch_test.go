//go:build linux

package modelfetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type sourceFixture struct {
	pins  []string
	files map[string]string
	index string
}

func sample(t *testing.T) sourceFixture {
	t.Helper()
	m := manifest{SchemaVersion: 2, MediaType: manifestType}
	f := sourceFixture{files: map[string]string{}}
	for kind, body := range map[string]string{"model": "weights", "config": "configuration", "template": "template"} {
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		d := descriptor{Digest: "sha256:" + sum, Size: int64(len(body)), MediaType: layerPrefix + kind}
		f.files[d.Digest] = body
		switch kind {
		case "config":
			d.MediaType = configType
			m.Config = d
		case "model":
			f.pins = append([]string{sum}, f.pins...)
			m.Layers = append(m.Layers, d)
			continue
		default:
			m.Layers = append(m.Layers, d)
		}
		f.pins = append(f.pins, sum)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f.index = string(b)
	return f
}

func reply(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}
}

func (f sourceFixture) body(r *http.Request) string {
	name := filepath.Base(r.URL.Path)
	if name == "latest" {
		return f.index
	}
	return f.files[name]
}

func (f sourceFixture) downloader(t *testing.T, tr roundTripFunc) (*fetcher, *bytes.Buffer) {
	t.Helper()
	log := &bytes.Buffer{}
	d, err := newFetcher(t.TempDir(), "", "https://first.example https://second.example", log)
	if err != nil {
		t.Fatal(err)
	}
	d.client.Transport = tr
	d.diskReserve = 0
	d.free = func(string) (uint64, error) { return fileCap, nil }
	return d, log
}

func (f sourceFixture) install(d *fetcher) error {
	return d.install(context.Background(), "sample", f.pins[0], f.indexPin(), f.pins)
}

func (f sourceFixture) indexPin() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(f.index)))
}

func TestSourcesRejectBadBytesAndUseTheNextMirror(t *testing.T) {
	f := sample(t)
	weight := "sha256:" + f.pins[0]
	d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("source request carried credentials")
		}
		if r.URL.Host == "registry.ollama.ai" {
			t.Error("registry used before the mirrors")
		}
		body := f.body(r)
		if strings.HasSuffix(r.URL.Path, weight) {
			if r.URL.Host == "first.example" {
				body = "corrupt"
			}
			if r.URL.Host == "second.example" && r.Header.Get("Range") != "" {
				t.Error("corrupt bytes survived fallback")
			}
		}
		return reply(r, 200, body), nil
	})
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
	for name, want := range f.files {
		b, err := os.ReadFile(filepath.Join(d.store, "models/blobs", strings.Replace(name, ":", "-", 1)))
		if err != nil || string(b) != want {
			t.Fatalf("blob %s = %q, %v", name, b, err)
		}
	}
	for _, want := range []string{"sha256-" + f.pins[0], "first.example", "second.example", "digest"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("source report misses %q: %s", want, log)
		}
	}
}

func TestSourcesResumeAndDiscardTruncatedResponses(t *testing.T) {
	for _, mode := range []string{"resume", "range", "ignored range", "truncated", "oversize", "timeout", "exhausted", "disk full", "disk unreadable", "missing pin", "unlisted digest", "index size", "wrong role"} {
		t.Run(mode, func(t *testing.T) {
			f := sample(t)
			weight := "sha256:" + f.pins[0]
			switch mode {
			case "unlisted digest":
				f.index = strings.ReplaceAll(f.index, f.pins[1], strings.Repeat("a", 64))
			case "index size":
				f.index = strings.Replace(f.index, `"size":7`, `"size":9223372036854775807`, 1)
			case "wrong role":
				f.index = strings.Replace(f.index, layerPrefix+"model", layerPrefix+"adapter", 1)
			}
			requests, wentToBlob, fallback := 0, 0, false
			reads := ""
			d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				requests++
				if strings.Contains(r.URL.Path, "/blobs/") {
					wentToBlob++
				}
				if r.URL.Host != "first.example" && (mode == "exhausted" || mode == "unlisted digest" || mode == "index size" || mode == "wrong role") {
					return reply(r, 404, ""), nil
				}
				body := f.body(r)
				if !strings.HasSuffix(r.URL.Path, weight) {
					return reply(r, 200, body), nil
				}
				if r.URL.Host != "first.example" {
					fallback = true
					return reply(r, 200, body), nil
				}
				reads = r.Header.Get("Range")
				switch mode {
				case "resume", "range":
					if reads == "" {
						t.Error("the interrupted file was downloaded from the start")
						return reply(r, 200, body), nil
					}
					resp := reply(r, 206, body[2:])
					resp.Header.Set("Content-Range", "bytes 2-6/7")
					if mode == "range" {
						resp.Header.Set("Content-Range", "bytes 1-5/7")
					}
					return resp, nil
				case "truncated":
					resp := reply(r, 200, body[:2])
					resp.ContentLength = 7
					return resp, nil
				case "oversize":
					resp := reply(r, 200, body+"extra")
					resp.ContentLength = -1
					return resp, nil
				case "timeout":
					if _, ok := r.Context().Deadline(); !ok {
						t.Error("source request has no deadline")
						return nil, errors.New("no deadline")
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				case "exhausted":
					return reply(r, 404, ""), nil
				}
				return reply(r, 200, body), nil
			})
			if mode == "resume" || mode == "range" || mode == "ignored range" {
				part := d.partial(f.pins[0], "https://first.example")
				if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(part, []byte("we"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "timeout" {
				d.timeout = 20 * time.Millisecond
			}
			if mode == "disk full" {
				d.free = func(string) (uint64, error) { return 0, nil }
			}
			if mode == "disk unreadable" {
				d.free = func(string) (uint64, error) { return 0, errors.New("cannot read free space") }
			}
			if mode == "missing pin" {
				f.pins = f.pins[:1]
			}
			err := f.install(d)
			switch mode {
			case "disk full", "disk unreadable", "unlisted digest", "index size", "wrong role", "missing pin":
				if err == nil || wentToBlob != 0 {
					t.Fatalf("unsafe input reached blob transfer: %v, %d", err, wentToBlob)
				}
				if mode == "missing pin" && requests != 0 {
					t.Fatalf("the fetcher contacted a source without all expected digests: %d", requests)
				}
				if mode == "disk unreadable" && !strings.Contains(log.String(), "cannot read free space") {
					t.Fatalf("unreadable disk became an empty disk: %s", log)
				}
			case "exhausted":
				if err == nil || !strings.Contains(err.Error(), "every source failed") || !strings.Contains(err.Error(), "sha256-"+f.pins[0]) || !strings.Contains(log.String(), f.pins[0]) {
					t.Fatalf("missing exhaustion report: %v, %s", err, log)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				wantFallback := mode == "range" || mode == "truncated" || mode == "oversize" || mode == "timeout"
				if fallback != wantFallback {
					t.Fatalf("fallback = %v, want %v: %s", fallback, wantFallback, log)
				}
				if mode == "truncated" && !strings.Contains(log.String(), "truncated file") {
					t.Fatalf("a short body was not identified: %s", log)
				}
				if mode == "oversize" && !strings.Contains(log.String(), "file exceeds the expected size") {
					t.Fatalf("a long body was not identified: %s", log)
				}
				if (mode == "resume" || mode == "ignored range") && reads != "bytes=2-" {
					t.Fatalf("resume header = %q", reads)
				}
				if _, err := os.Stat(d.partial(f.pins[0], "https://first.example")); !os.IsNotExist(err) {
					t.Fatalf("partial file survived: %v", err)
				}
			}
		})
	}
}

func TestSourceURLsRefuseCredentialsAndInsecureRedirects(t *testing.T) {
	for _, url := range []string{"https://user:pass@example.org", "https://example.org/?token=value", "http://localhost", "http://192.0.2.1", "file:///mnt/share"} {
		if _, err := sourceURL(url, false); err == nil {
			t.Errorf("accepted source %s", url)
		}
	}
	for _, url := range []string{"http://127.0.0.1:8000", "http://[::1]:8000", "https://mirror.example/weights"} {
		if _, err := sourceURL(url, false); err != nil {
			t.Errorf("refused source %s: %v", url, err)
		}
	}
	f := sample(t)
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1" {
			t.Fatal("redirect downgraded a secure source to HTTP")
		}
		resp := reply(r, 302, "")
		resp.Header.Set("Location", "http://127.0.0.1/file")
		return resp, nil
	})
	if err := f.install(d); err == nil || !strings.Contains(err.Error(), "every source failed") {
		t.Fatalf("unsafe redirect did not fail: %v", err)
	}
}

func TestImportCopiesVerifiedFilesWithoutFollowingLinks(t *testing.T) {
	for _, mode := range []string{"valid", "corrupt", "file symlink", "directory symlink", "root symlink", "escape"} {
		t.Run(mode, func(t *testing.T) {
			f := sample(t)
			source := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				path := filepath.Join(source, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o444); err != nil {
					t.Fatal(err)
				}
			}
			const indexPath = "models/manifests/registry.ollama.ai/library/sample/latest"
			write(indexPath, f.index)
			for name, body := range f.files {
				write("models/blobs/"+strings.Replace(name, ":", "-", 1), body)
			}
			weight := "models/blobs/sha256-" + f.pins[0]
			link := func(from, to string) {
				t.Helper()
				if err := os.Symlink(from, to); err != nil {
					t.Fatal(err)
				}
			}
			outside := t.TempDir()
			switch mode {
			case "corrupt", "file symlink":
				path := filepath.Join(source, weight)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if mode == "corrupt" {
					write(weight, "corrupt")
				} else {
					other := filepath.Join(outside, "weights")
					if err := os.WriteFile(other, []byte("weights"), 0o444); err != nil {
						t.Fatal(err)
					}
					link(other, path)
				}
			case "directory symlink":
				if err := os.Rename(filepath.Join(source, "models/blobs"), filepath.Join(outside, "blobs")); err != nil {
					t.Fatal(err)
				}
				link(filepath.Join(outside, "blobs"), filepath.Join(source, "models/blobs"))
			case "root symlink":
				link(source, filepath.Join(outside, "link"))
				source = filepath.Join(outside, "link")
			case "escape":
				if fd, err := openImport(filepath.Join(source, "models"), "../"+indexPath); err == nil {
					fd.Close()
					t.Fatal("opened path above import")
				}
				return
			}
			d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				if mode == "valid" {
					t.Error("a full import contacted the registry")
				}
				return reply(r, 404, ""), nil
			})
			d.importDir = source
			err := f.install(d)
			got, readErr := os.ReadFile(filepath.Join(d.store, weight))
			if mode == "valid" {
				if err != nil || readErr != nil || string(got) != "weights" || !strings.Contains(log.String(), "import") {
					t.Fatalf("import did not publish the verified file: %v, %v, %s", err, readErr, log)
				}
				a, e1 := os.Stat(filepath.Join(source, weight))
				b, e2 := os.Stat(filepath.Join(d.store, weight))
				if e1 != nil || e2 != nil || os.SameFile(a, b) {
					t.Fatal("expected an independent copy")
				}
			} else if err == nil || !os.IsNotExist(readErr) {
				t.Fatalf("unsafe import succeeded: %v, %v", err, readErr)
			}
		})
	}
}

type interruptedBody struct {
	io.Reader
}

func (b interruptedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return 0, context.DeadlineExceeded
	}
	return n, err
}

func (interruptedBody) Close() error { return nil }

func TestInterruptedTransferKeepsOnlyItsOwnPartial(t *testing.T) {
	f := sample(t)
	weight := "sha256:" + f.pins[0]
	runs := 0
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "first.example" {
			if r.Header.Get("Range") != "" {
				t.Fatal("a different source got a range for interrupted bytes")
			}
			return reply(r, 404, ""), nil
		}
		if !strings.HasSuffix(r.URL.Path, weight) {
			return reply(r, 200, f.body(r)), nil
		}
		if runs == 0 {
			resp := reply(r, 200, f.body(r))
			resp.Body = interruptedBody{strings.NewReader("we")}
			return resp, nil
		}
		if r.Header.Get("Range") != "bytes=2-" {
			t.Fatal("the second run lost the interrupted bytes")
		}
		resp := reply(r, 206, f.body(r)[2:])
		resp.Header.Set("Content-Range", "bytes 2-6/7")
		return resp, nil
	})
	if err := f.install(d); err == nil {
		t.Fatal("an interrupted transfer was published")
	}
	runs++
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultRegistryNeedsNoConfiguredMirror(t *testing.T) {
	f, err := newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil || len(f.origins) != 1 || f.origins[0] != "https://registry.ollama.ai" {
		t.Fatalf("the empty mirror list no longer selects only the public registry: %v, %v", f, err)
	}
}

func TestSourceTimeLimitSpansTheFiles(t *testing.T) {
	synctest.Test(t, testSourceTimeLimitSpansTheFiles)
}

func testSourceTimeLimitSpansTheFiles(t *testing.T) {
	f := sample(t)
	exhausted := false
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "first.example" && strings.Contains(r.URL.Path, "/blobs/") {
			if exhausted {
				t.Fatal("the exhausted source got a fresh time limit")
			}
			<-r.Context().Done()
			exhausted = true
			return nil, r.Context().Err()
		}
		return reply(r, 200, f.body(r)), nil
	})
	d.timeout = 20 * time.Millisecond
	if err := f.install(d); err != nil || !exhausted {
		t.Fatalf("the next source did not finish the model: %v", err)
	}
}

func TestModelStoreAllowsOnlyOneWriter(t *testing.T) {
	synctest.Test(t, testModelStoreAllowsOnlyOneWriter)
}

func testModelStoreAllowsOnlyOneWriter(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("a second writer contacted a source")
		return nil, nil
	})
	dir := filepath.Join(d.store, "models")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(dir, ".dendra-fetch.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.install(ctx, "sample", f.pins[0], f.indexPin(), f.pins); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second writer got the store: %v", err)
	}
}

func TestSharedEngineInitializersWaitForTheStore(t *testing.T) {
	synctest.Test(t, testSharedEngineInitializersWaitForTheStore)
}

func testSharedEngineInitializersWaitForTheStore(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 200, f.body(r)), nil
	})
	dir := filepath.Join(d.store, "models")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(dir, ".dendra-fetch.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	fd := int(lock.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	release := time.AfterFunc(20*time.Millisecond, func() {
		released <- syscall.Flock(fd, syscall.LOCK_UN)
	})
	defer release.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.install(ctx, "sample", f.pins[0], f.indexPin(), f.pins); err != nil {
		t.Fatalf("the second initializer failed before the shared engine store was available: %v", err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

func TestImportCannotShareTheDestination(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 404, ""), nil
	})
	d.importDir = d.store
	if err := f.install(d); err == nil || !strings.Contains(err.Error(), "same folder") {
		t.Errorf("the import folder could also be used as the store: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.store, "models")); !os.IsNotExist(err) {
		t.Errorf("the store modified the import folder: %v", err)
	}
}

func TestFallbackRemovesAnInterruptedPartialAfterSuccess(t *testing.T) {
	f := sample(t)
	weight := "sha256:" + f.pins[0]
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		resp := reply(r, 200, f.body(r))
		if r.URL.Host == "first.example" && strings.HasSuffix(r.URL.Path, weight) {
			resp.Body = interruptedBody{strings.NewReader("we")}
		}
		return resp, nil
	})
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
	part := d.partial(f.pins[0], "https://first.example")
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("the discarded source still occupies disk after a complete copy: %v", err)
	}
}
