package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type checkpointHTTP func(*http.Request) (*http.Response, error)

func (f checkpointHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckpointWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt")
	const server = "https://front.example/rpc"
	for _, fault := range []string{"three days", "one second less", "ended", "other point", "other signature", "missing receipt", "missing end"} {
		t.Run(fault, func(t *testing.T) {
			a := frontApp(t, server+"/status", nil, map[string]string{"DENDRA_ALERT_CHECKPOINT": path})
			now := time.Now().UTC()
			a.now = func() time.Time { return now }
			end := now.Add(72 * time.Hour)
			if fault == "one second less" {
				end = end.Add(-time.Second)
			}
			if fault == "ended" {
				end = now.Add(-time.Hour)
			}
			doc := fmt.Sprintf(`{"point":"%x","signature":"%x","expires":%q}`, sha256.Sum256([]byte("point")), sha256.Sum256([]byte("signature")), end.Format(time.RFC3339Nano))
			if fault == "missing end" {
				doc = "{}"
			}
			if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
				t.Fatal(err)
			}
			if fault == "missing receipt" {
				os.Remove(path)
			}
			a.client.Transport = checkpointHTTP(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.String() {
				case server + "/status":
					body = frontGoodBody
				case server + "/snapshots/mainnet-checkpoint.conf":
					body = "point"
				case server + "/snapshots/mainnet-checkpoint.conf.sig":
					body = "signature"
				default:
					t.Fatal(r.URL)
				}
				if fault == "other "+body {
					body = "other"
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			got := a.checkFront(context.Background())
			switch fault {
			case "three days":
				if got.Err != nil || len(got.Findings) != 0 || !strings.Contains(got.Note, "3.00 days") {
					t.Fatal(got)
				}
			case "one second less", "ended":
				if len(got.Findings) != 1 || !strings.Contains(got.Findings[0].Text, end.Format(time.RFC3339)) {
					t.Fatal(got)
				}
			default:
				if got.Err == nil {
					t.Fatal("unreadable point passed", got)
				}
			}
		})
	}
}
