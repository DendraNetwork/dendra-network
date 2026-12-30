//go:build linux

package modelfetch

import (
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
	"testing"
	"testing/synctest"
	"time"
)

const sampleIndexPath = "models/manifests/registry.ollama.ai/library/sample/latest"

// A configured mirror relabels two pinned auxiliary blobs (template <-> license).
func TestMirrorCannotRelabelPinnedBlobs(t *testing.T) {
	f := sample(t)
	lic := "license text"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(lic)))
	f.files["sha256:"+sum] = lic
	f.pins = append(f.pins, sum)
	var m manifest
	if err := json.Unmarshal([]byte(f.index), &m); err != nil {
		t.Fatal(err)
	}
	m.Layers = append(m.Layers, descriptor{Digest: "sha256:" + sum, Size: int64(len(lic)), MediaType: layerPrefix + "license"})
	honest := encodeIndex(t, m)
	f.index = string(honest)
	var h manifest
	decodeIndex(t, honest, &h)
	for i := range h.Layers {
		switch h.Layers[i].MediaType {
		case layerPrefix + "template":
			h.Layers[i].MediaType = layerPrefix + "license"
		case layerPrefix + "license":
			h.Layers[i].MediaType = layerPrefix + "template"
		}
	}
	hostile := encodeIndex(t, h)
	registryIndex := false
	d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/manifests/latest") {
			if r.URL.Host == "first.example" {
				return reply(r, 200, string(hostile)), nil
			}
			if r.URL.Host != "registry.ollama.ai" {
				return reply(r, 404, ""), nil
			}
			registryIndex = true
		}
		return reply(r, 200, f.body(r)), nil
	})
	if err := f.install(d); err != nil {
		t.Fatalf("install refused: %v", err)
	}
	if !strings.Contains(log.String(), "model index sample from https://first.example refused: model index has sha256 ") {
		t.Fatalf("the rejected index and source were not named: %s", log)
	}
	written, err := os.ReadFile(filepath.Join(d.store, sampleIndexPath))
	if err != nil {
		t.Fatal(err)
	}
	var got manifest
	decodeIndex(t, written, &got)
	for _, l := range got.Layers {
		if l.MediaType == layerPrefix+"template" && f.files[l.Digest] != "template" {
			t.Fatalf("the written template contains %q", f.files[l.Digest])
		}
	}
	if !registryIndex {
		t.Fatal("the next eligible source was not asked for an index")
	}

}

// A configured mirror puts the template blob in the config slot and the config blob among the layers.
func TestMirrorCannotSwapConfigSlot(t *testing.T) {
	f := sample(t)
	var h manifest
	decodeIndex(t, []byte(f.index), &h)
	realCfg := h.Config
	swapped := false
	for i := range h.Layers {
		if h.Layers[i].MediaType == layerPrefix+"template" {
			tmpl := h.Layers[i]
			h.Config = descriptor{Digest: tmpl.Digest, Size: tmpl.Size, MediaType: configType}
			h.Layers[i] = descriptor{Digest: realCfg.Digest, Size: realCfg.Size, MediaType: configType}
			swapped = true
		}
	}
	if !swapped {
		t.Fatal("fixture has no template")
	}
	hostile := encodeIndex(t, h)
	d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/manifests/latest") && r.URL.Host == "first.example" {
			return reply(r, 200, string(hostile)), nil
		}
		return reply(r, 200, f.body(r)), nil
	})
	if err := f.install(d); err != nil {
		t.Fatalf("install refused: %v", err)
	}
	if !strings.Contains(log.String(), "model index sample from https://first.example refused: model index has sha256 ") {
		t.Fatalf("the rejected index and source were not named: %s", log)
	}
	written, err := os.ReadFile(filepath.Join(d.store, sampleIndexPath))
	if err != nil {
		t.Fatal(err)
	}
	var got manifest
	decodeIndex(t, written, &got)
	if got.Config != realCfg {
		t.Fatalf("the written config slot holds %s, expected %s", got.Config.Digest, realCfg.Digest)
	}

}

type eofAfterDeadline struct {
	r   io.Reader
	ctx context.Context
}

func (b *eofAfterDeadline) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		<-b.ctx.Done()
		time.Sleep(5 * time.Millisecond)
		return 0, io.EOF
	}
	return n, err
}

func (*eofAfterDeadline) Close() error { return nil }

// The source deadline expires after the body arrives and before the final hash.
func TestCompleteDownloadSurvivesSourceDeadline(t *testing.T) {
	synctest.Test(t, testCompleteDownloadSurvivesSourceDeadline)
}

func testCompleteDownloadSurvivesSourceDeadline(t *testing.T) {
	f := sample(t)
	weight := "sha256:" + f.pins[0]
	var ranges []string
	slow := true
	d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "first.example" {
			return reply(r, 404, ""), nil
		}
		resp := reply(r, 200, f.body(r))
		if strings.HasSuffix(r.URL.Path, weight) {
			ranges = append(ranges, r.Header.Get("Range"))
			if slow {
				resp.Body = &eofAfterDeadline{strings.NewReader(f.body(r)), r.Context()}
			}
		}
		return resp, nil
	})
	for name, body := range f.files {
		if name != weight {
			writeSampleFile(t, d.store, filepath.Join("models/blobs", strings.Replace(name, ":", "-", 1)), body)
		}
	}
	d.timeout = 200 * time.Millisecond
	err := f.install(d)
	if err != nil {
		t.Fatalf("the deadline interrupted verification of a complete download: %v; log: %s", err, log)
	}
	slow = false
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 {
		t.Fatalf("the complete download was requested again: %q; first run: %v", ranges, err)
	}
}

func encodeIndex(t *testing.T, m manifest) []byte {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decodeIndex(t *testing.T, data []byte, m *manifest) {
	t.Helper()
	if err := json.Unmarshal(data, m); err != nil {
		t.Fatal(err)
	}
}

func TestPartialsStayOutsideEngineBlobs(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("checking the partial path contacted a source")
		return nil, nil
	})
	blobs := filepath.Join(d.store, "models/blobs")
	part := d.partial(f.pins[0], "https://first.example")
	if strings.HasPrefix(part, blobs+string(os.PathSeparator)) {
		t.Fatalf("the partial is inside the engine's blob directory: %s", part)
	}
}

func TestCorruptStoreBlobIsRemovedOnExhaustion(t *testing.T) {
	f := sample(t)
	d, log := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			return reply(r, 200, f.index), nil
		}
		return reply(r, 404, ""), nil
	})
	weight := "sha256-" + f.pins[0]
	writeSampleFile(t, d.store, sampleIndexPath, f.index)
	path := writeSampleFile(t, d.store, filepath.Join("models/blobs", weight), "corrupt")
	for name, body := range f.files {
		if name != "sha256:"+f.pins[0] {
			writeSampleFile(t, d.store, filepath.Join("models/blobs", strings.Replace(name, ":", "-", 1)), body)
		}
	}
	if err := f.install(d); err == nil || !strings.Contains(log.String(), weight+" from the local store refused") {
		t.Fatalf("the corrupt blob was not reported: %v, %s", err, log)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the corrupt blob survived all sources failing: %v", err)
	}
}

func TestMissingImportIsNamedWithTheClearSetting(t *testing.T) {
	f := sample(t)
	d, log := f.downloader(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("the intact store contacted a source")
		return nil, nil
	})
	d.importDir = filepath.Join(t.TempDir(), "missing import")
	writeSampleFile(t, d.store, sampleIndexPath, f.index)
	for name, body := range f.files {
		writeSampleFile(t, d.store, filepath.Join("models/blobs", strings.Replace(name, ":", "-", 1)), body)
	}
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), d.importDir) || !strings.Contains(log.String(), "DENDRA_MODEL_IMPORT=") {
		t.Fatalf("the missing import and the gesture were not reported: %s", log)
	}
}

func writeSampleFile(t *testing.T, root, name, content string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSourceBudgetFitsSlowLinksAndCanBeSet(t *testing.T) {
	t.Setenv("DENDRA_MODEL_SOURCE_TIMEOUT", "")
	d, err := newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil || d.timeout < 24*time.Hour {
		t.Fatalf("the default does not allow 24 hours per source: %v, %v", d, err)
	}
	t.Setenv("DENDRA_MODEL_SOURCE_TIMEOUT", "36h")
	d, err = newFetcher(t.TempDir(), "", "", io.Discard)
	if err != nil || d.timeout != 36*time.Hour {
		t.Fatalf("the configured transfer time was not used: %v, %v", d, err)
	}
	for _, raw := range []string{"0s", "169h", "unreadable"} {
		t.Setenv("DENDRA_MODEL_SOURCE_TIMEOUT", raw)
		if _, err := newFetcher(t.TempDir(), "", "", io.Discard); err == nil || !strings.Contains(err.Error(), raw) {
			t.Fatalf("invalid timeout %q was not refused and named: %v", raw, err)
		}
	}
}

func TestSourceExhaustionExplainsHowToRetry(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 404, ""), nil
	})
	err := f.install(d)
	for _, want := range []string{d.timeout.String(), "pinned model files", "run `bash deploy/mainnet-miner/install.sh --network mainnet --yes`", "DENDRA_MODEL_SOURCE_TIMEOUT"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("the exhaustion report misses %q: %v", want, err)
		}
	}
}

func TestPublishedIndexKeepsItsPinnedBytes(t *testing.T) {
	f := sample(t)
	f.index = " \n" + f.index + "\n"
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		return reply(r, 200, f.body(r)), nil
	})
	if err := f.install(d); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(d.store, sampleIndexPath))
	if err != nil || string(data) != f.index {
		t.Fatalf("the written index differs from the pinned bytes: %q, %v", data, err)
	}
}

func TestConfigMediaTypeIsReservedForTheConfigSlot(t *testing.T) {
	f := sample(t)
	var m manifest
	decodeIndex(t, []byte(f.index), &m)
	for i, layer := range m.Layers {
		if layer.MediaType == layerPrefix+"template" {
			m.Layers[i].MediaType = configType
		}
	}
	f.index = string(encodeIndex(t, m))
	d, _ := f.downloader(t, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			t.Error("an invalid index reached blob transfer")
		}
		return reply(r, 200, f.body(r)), nil
	})
	if err := f.install(d); err == nil {
		t.Fatal("a layer used the config media type")
	}
}

func TestMissingIndexPinDoesNotContactSources(t *testing.T) {
	f := sample(t)
	d, _ := f.downloader(t, func(*http.Request) (*http.Response, error) {
		t.Error("a source was contacted without a signed index pin")
		return nil, errors.New("source should not be called")
	})
	if err := d.install(context.Background(), "sample", f.pins[0], "", f.pins); err == nil || !strings.Contains(err.Error(), "model index pin") {
		t.Fatalf("the missing index pin was not named: %v", err)
	}
}
