//go:build linux

package modelfetch

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfiguredMirrorsAreValidated(t *testing.T) {
	for _, address := range []string{
		"https://user@example.org", "http://mirror.example", "http://localhost",
		"https://mirror.example/weights#fragment", "https://mirror.example/weights?",
	} {
		t.Run(address, func(t *testing.T) {
			if _, err := newFetcher(t.TempDir(), "", address, io.Discard); err == nil {
				t.Fatal("invalid mirror accepted")
			}
		})
	}
}

func TestModelSourceRedirects(t *testing.T) {
	for _, tc := range []struct {
		name, origin, target string
		follow               bool
	}{
		{"clear remote", "http://127.0.0.1", "http://remote.example/file", false},
		{"credentials", "https://first.example", "https://user@example.net/file", false},
		{"mirror query", "https://first.example", "https://remote.example/file?sig=example", false},
		{"signed registry query", registry, "https://cdn.example/file?sig=example", true},
		{"secure mirror", "https://first.example", "https://cdn.example/file", true},
		{"redirected loopback", "http://127.0.0.1", "http://127.0.0.2/file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sample(t)
			requests := 0
			client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
				requests++
				if requests == 1 {
					resp := reply(r, 302, "")
					resp.Header.Set("Location", tc.target)
					return resp, nil
				}
				for _, header := range []string{"Referer", "Authorization", "Cookie", "Proxy-Authorization"} {
					if r.Header.Get(header) != "" {
						t.Errorf("redirect carried %s", header)
					}
				}
				return reply(r, 200, "ok"), nil
			})
			resp, err := client.request(context.Background(), tc.origin+"/source", "", "")
			if resp != nil {
				resp.Body.Close()
			}
			if tc.follow && (requests != 2 || err != nil) || !tc.follow && (requests != 1 || err == nil) {
				t.Fatalf("redirect followed=%v, requests=%d, error=%v", tc.follow, requests, err)
			}
			if err != nil && strings.Contains(err.Error(), tc.target) {
				t.Fatalf("redirect target leaked: %v", err)
			}
		})
	}
}

func TestImportIndexDoesNotFollowSymlinks(t *testing.T) {
	f := sample(t)
	client, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 404, ""), nil
	})
	client.importDir = t.TempDir()
	path := "models/manifests/registry.ollama.ai/library/sample/latest"
	outside := writeSampleFile(t, t.TempDir(), "index", f.index)
	if err := os.MkdirAll(filepath.Join(client.importDir, filepath.Dir(path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(client.importDir, path)); err != nil {
		t.Fatal(err)
	}
	for name, content := range f.files {
		writeSampleFile(t, client.importDir, filepath.Join("models/blobs", strings.Replace(name, ":", "-", 1)), content)
	}
	if err := f.install(client); err == nil || !strings.Contains(log.String(), "model index sample from import refused") {
		t.Fatalf("symlinked import index was not refused: %v, %s", err, log)
	}
}

func TestCompletePartialIsHashedBeforePublishing(t *testing.T) {
	f := sample(t)
	client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 503, ""), nil
	})
	digest := "sha256:" + f.pins[0]
	d := descriptor{Digest: digest, Size: int64(len(f.files[digest]))}
	origin := "https://first.example"
	part := client.partial(f.pins[0], origin)
	target := filepath.Join(client.store, blobName(d))
	ctx := context.Background()
	writeSampleFile(t, client.store, filepath.Join(downloadDir, filepath.Base(part)), strings.ToUpper(f.files[digest]))
	if err := client.copyBlob(ctx, ctx, origin, "library/sample", target, part, d); err == nil {
		t.Fatal("a corrupt complete partial was published")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("unverified blob exists: %v", err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("corrupt partial survived: %v", err)
	}
}

func TestBadFinalHashDiscardsPartial(t *testing.T) {
	f := sample(t)
	digest := "sha256:" + f.pins[0]
	body := f.files[digest]
	d := descriptor{Digest: digest, Size: int64(len(body))}
	client, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 200, strings.ToUpper(body)), nil
	})
	origin := "https://first.example"
	part := client.partial(f.pins[0], origin)
	if err := os.MkdirAll(filepath.Dir(part), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := client.copyBlob(ctx, ctx, origin, "library/sample", filepath.Join(client.store, blobName(d)), part, d); err == nil {
		t.Fatal("a wrong hash was accepted")
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatalf("corrupt partial survived: %v", err)
	}
}
