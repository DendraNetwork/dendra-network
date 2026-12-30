//go:build linux

package modelfetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

func TestBoundedPartialSurvivesTransferFailure(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		readErr      error
		status       int
		spaceErr     error
	}{
		{name: "short content length", readErr: io.ErrUnexpectedEOF},
		{name: "http2 stream", readErr: http2.StreamError{Code: http2.ErrCodeCancel}},
		{name: "http2 goaway before eof", readErr: errors.New(goAwayText + "; LastStreamID=0, ErrCode=NO_ERROR, debug=\"\"")},
		{name: "disk write failure", readErr: syscall.ENOSPC},
		{name: "transient server failure", status: 503, prefix: "we"},
		{name: "rate limit", status: 429, prefix: "we"},
		{name: "range unavailable", status: 416, prefix: "we"},
		{name: "no space", prefix: "we"},
		{name: "statfs failure", prefix: "we", spaceErr: syscall.EIO},
		{name: "ignored range and no space", status: 200, prefix: "we"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sample(t)
			origin := "https://first.example"
			digest := "sha256:" + f.pins[0]
			body := f.files[digest]
			d := descriptor{Digest: digest, Size: int64(len(body))}
			runs := 0
			client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				if runs > 0 {
					if tc.name == "http2 goaway before eof" {
						t.Fatal("a complete partial was requested again")
					}
					if r.Header.Get("Range") != "bytes=2-" {
						t.Fatalf("resume header = %q", r.Header.Get("Range"))
					}
					resp := reply(r, 206, body[2:])
					resp.Header.Set("Content-Range", "bytes 2-6/7")
					return resp, nil
				}
				if tc.readErr != nil {
					resp := reply(r, 200, body)
					prefix := body[:2]
					if tc.name == "http2 goaway before eof" {
						prefix = body
					}
					resp.Body = errorAtEOF{strings.NewReader(prefix), tc.readErr}
					return resp, nil
				}
				return reply(r, tc.status, body), nil
			})
			if tc.status == 0 && tc.readErr == nil {
				client.free = func(string) (uint64, error) { return 4, tc.spaceErr }
			}
			if tc.status == 200 {
				client.free = func(string) (uint64, error) { return 5, nil }
			}
			part := client.partial(f.pins[0], origin)
			if tc.prefix != "" {
				writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(part)), tc.prefix)
			} else if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(client.store, blobName(d))
			ctx := context.Background()
			err := client.copyBlob(ctx, ctx, origin, "library/sample", target, part, d)
			if err == nil {
				t.Fatal("a failed transfer was published")
			}
			switch {
			case tc.spaceErr != nil:
				if !strings.Contains(err.Error(), "cannot check free disk space") || !errors.Is(err, tc.spaceErr) {
					t.Fatalf("lost statfs failure: %v", err)
				}
			case tc.status == 0 && tc.readErr == nil:
				if !strings.Contains(err.Error(), "need 5 bytes of free disk space, have 4") {
					t.Fatalf("incorrect resume space: %v", err)
				}
			case tc.status == 200:
				if !strings.Contains(err.Error(), "need 7 bytes of free disk space, have 5") {
					t.Fatalf("incorrect space without a range: %v", err)
				}
			}
			want := body[:2]
			if tc.name == "http2 goaway before eof" {
				want = body
			}
			if got, err := os.ReadFile(part); err != nil || string(got) != want {
				t.Fatalf("partial = %q, want %q (%v)", got, want, err)
			}
			runs++
			client.free = func(string) (uint64, error) { return 5, nil }
			if err := client.copyBlob(ctx, ctx, origin, "library/sample", target, part, d); err != nil {
				t.Fatal(err)
			}
			if err := verifyFile(ctx, target, d); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type errorAtEOF struct {
	io.Reader
	err error
}

func (b errorAtEOF) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return n, b.err
	}
	return n, err
}

func (errorAtEOF) Close() error { return nil }

func TestStalledSourceFallsBackWithProgress(t *testing.T) {
	for _, item := range []string{"index", "blob"} {
		t.Run(item, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := sample(t)
				fellBack := false
				client, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
					body := f.body(r)
					resp := reply(r, 200, body)
					stall := item == "index" && body == f.index || item == "blob" && strings.HasSuffix(r.URL.Path, f.pins[0])
					if stall && r.URL.Host == "first.example" {
						resp.Body = &stallBody{strings.NewReader(body[:2]), r.Context()}
					} else if stall && r.URL.Host == "second.example" {
						fellBack = true
					}
					return resp, nil
				})
				client.idle = 30 * time.Millisecond
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				if err := client.install(ctx, "sample", f.pins[0], f.indexPin(), f.pins); err != nil || !fellBack {
					t.Fatalf("stalled %s blocked fallback: %v", item, err)
				}
				if !strings.Contains(log.String(), "no response data for") ||
					item == "blob" && !strings.Contains(log.String(), "from https://first.example: 0 of 7 bytes") {
					t.Fatalf("missing source progress or idle error: %s", log)
				}
			})
		})
	}
}

type stallBody struct {
	io.Reader
	ctx context.Context
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	return n, err
}

func (*stallBody) Close() error { return nil }

func TestActiveSourceRenewsIdleDeadline(t *testing.T) {
	synctest.Test(t, testActiveSourceRenewsIdleDeadline)
}

func testActiveSourceRenewsIdleDeadline(t *testing.T) {
	f := sample(t)
	client, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "first.example" {
			t.Fatal("fell back while the source was sending data")
		}
		body := f.body(r)
		resp := reply(r, 200, body)
		if strings.HasSuffix(r.URL.Path, f.pins[0]) {
			resp.Body = &pacedBody{strings.NewReader(body), r.Context()}
		}
		return resp, nil
	})
	client.idle = 125 * time.Millisecond
	client.progressEvery = 20 * time.Millisecond
	if err := f.install(client); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "from https://first.example: 2 of 7 bytes") {
		t.Fatalf("missing progress during the transfer: %s", log)
	}
}

type pacedBody struct {
	*strings.Reader
	ctx context.Context
}

func (b *pacedBody) Read(p []byte) (int, error) {
	if b.Len() == 0 {
		return 0, io.EOF
	}
	select {
	case <-time.After(25 * time.Millisecond):
		return b.Reader.Read(p[:1])
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (*pacedBody) Close() error { return nil }

func TestVerifiedBlobClearsFormerMirrorPartials(t *testing.T) {
	f := sample(t)
	client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		t.Fatal("a locally verified blob needed a source")
		return nil, nil
	})
	digest := "sha256:" + f.pins[0]
	body := f.files[digest]
	d := descriptor{Digest: digest, Size: int64(len(body))}
	writeSampleFile(t, client.store, filepath.Join("models/blobs", blobName(d)), body)
	path := client.partial(f.pins[0], "https://former.example")
	writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(path)), body[:2])
	other := client.partial(f.pins[1], "https://former.example")
	writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(other)), "other")
	if err := client.fetchBlob(context.Background(), "library/sample", d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("former mirror's partial survived: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("partial for another digest was removed: %v", err)
	}
}

func TestModelStoreLockWaitIsNamed(t *testing.T) {
	synctest.Test(t, testModelStoreLockWaitIsNamed)
}

func testModelStoreLockWaitIsNamed(t *testing.T) {
	f := sample(t)
	client, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		t.Fatal("opened a source while another initializer held the lock")
		return nil, nil
	})
	lockPath := writeSampleFile(t, client.store, "models/.dendra-fetch.lock", "")
	lock, err := os.Open(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = client.install(ctx, "sample", f.pins[0], f.indexPin(), f.pins)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(log.String(), "waiting for the model store lock") {
		t.Fatalf("lock wait = %v, %s", err, log)
	}
}

func TestCanceledHashKeepsCompletePartial(t *testing.T) {
	for _, ready := range []bool{false, true} {
		name := "after transfer"
		if ready {
			name = "on resume"
		}
		t.Run(name, func(t *testing.T) {
			f := sample(t)
			digest := "sha256:" + f.pins[0]
			body := f.files[digest]
			d := descriptor{Digest: digest, Size: int64(len(body))}
			client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				if ready {
					t.Fatal("a complete partial was requested again")
				}
				return reply(r, 200, body), nil
			})
			origin := "https://first.example"
			part := client.partial(f.pins[0], origin)
			if ready {
				writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(part)), body)
			} else if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(client.store, blobName(d))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := client.copyBlob(ctx, context.Background(), origin, "library/sample", target, part, d); !errors.Is(err, context.Canceled) {
				t.Fatalf("hash with canceled context: %v", err)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("unverified blob exists: %v", err)
			}
			if err := verifyFile(context.Background(), part, d); err != nil {
				t.Fatalf("complete partial lost: %v", err)
			}
		})
	}
}

func TestOversizedPartialRestartsAtZero(t *testing.T) {
	f := sample(t)
	digest := "sha256:" + f.pins[0]
	body := f.files[digest]
	d := descriptor{Digest: digest, Size: int64(len(body))}
	client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "" {
			t.Fatalf("oversized partial requested %s", r.Header.Get("Range"))
		}
		return reply(r, 200, body), nil
	})
	origin := "https://first.example"
	part := client.partial(f.pins[0], origin)
	writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(part)), body+"oversized")
	target := filepath.Join(client.store, blobName(d))
	ctx := context.Background()
	if err := client.copyBlob(ctx, ctx, origin, "library/sample", target, part, d); err != nil {
		t.Fatal(err)
	}
	if err := verifyFile(ctx, target, d); err != nil {
		t.Fatal(err)
	}
}

func TestDiskFreeReportsBytesAndReadErrors(t *testing.T) {
	dir := t.TempDir()
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	bytes, err := diskFree(dir)
	if err != nil || bytes <= st.Bavail || bytes%uint64(st.Bsize) != 0 {
		t.Fatalf("available bytes = %d, statfs blocks = %d, block size = %d, error = %v", bytes, st.Bavail, st.Bsize, err)
	}
	if _, err := diskFree(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreadable disk became an empty disk: %v", err)
	}
}

// A GOAWAY that closed the connection is an interrupted source, whichever HTTP/2 transport reports it; any
// other unknown failure keeps the caller's fallback.
func TestSourceNetworkErrorReadsGoAway(t *testing.T) {
	fallback := errors.New("fallback")
	goAway := errors.Join(errors.New("Get \"https://first.example\""), errors.New(goAwayText+"; LastStreamID=0, ErrCode=NO_ERROR, debug=\"\""))
	if got := sourceNetworkError(goAway, fallback); got != errInterruptedSource {
		t.Fatalf("a GOAWAY became %v", got)
	}
	if got := sourceNetworkError(errors.New("unrelated failure"), fallback); got != fallback {
		t.Fatalf("an unrelated failure became %v", got)
	}
}
