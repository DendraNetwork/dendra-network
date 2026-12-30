package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUnavailableWorkEngine(t *testing.T) {
	workPeer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) })
	m := miner{dir: t.TempDir(), engine: engine{Name: "ollama", Endpoint: "http://localhost", Model: "worker"}}
	if why := m.readyForRequest(); why != "work engine is unavailable" {
		t.Fatalf("unexpected work refusal %q", why)
	}
}

func TestPlacementAfterWorkReload(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		allowed     bool
	}{
		{"processor", `,"size_vram":0`, false}, {"unmeasured", "", false}, {"partial", `,"size_vram":1`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := miner{dir: t.TempDir(), mainnetWork: true, engine: engine{Name: "ollama", Endpoint: "http://localhost", Model: "work"}}
			var reads, loads atomic.Int32
			workPeer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/generate":
					io.Copy(io.Discard, r.Body)
					loads.Add(1)
					fmt.Fprint(w, "{}")
				case "/api/ps":
					switch reads.Add(1) {
					case 1:
						fmt.Fprint(w, `{"models":[{"name":"work","size":100,"size_vram":100}]}`)
					case 2:
						fmt.Fprint(w, `{"models":[]}`)
					default:
						fmt.Fprintf(w, `{"models":[{"model":"work:latest","size":100%s}]}`, tc.field)
					}
				default:
					t.Error(r.URL)
				}
			})
			if why := m.readyForRequest(); why != "" {
				t.Fatal(why)
			}
			for range 2 {
				if why := m.readyForRequest(); (why == "") != tc.allowed || !tc.allowed && !strings.Contains(why, "size_vram") {
					t.Errorf("work admission: %q", why)
				}
			}
			if loads.Load() != 1 {
				t.Errorf("got %d reloads", loads.Load())
			}
			if !tc.allowed {
				fakeCLI(t, "exit 1")
				if ok, why := m.newProver(nil).Allowed(); ok || !strings.Contains(why, "size_vram") {
					t.Errorf("proof admission: %t %q", ok, why)
				}
			}
		})
	}
}

func TestWorkOutageHoldsProof(t *testing.T) {
	for _, source := range []string{"queue", "journal"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var down atomic.Bool
				workPeer(t, func(w http.ResponseWriter, r *http.Request) {
					if source == "queue" && down.Load() {
						w.WriteHeader(503)
						return
					}
					fmt.Fprint(w, `{"req":[],"res":[]}`)
				})
				m := miner{id: "m1", dir: t.TempDir(), mainnetWork: true, engine: engine{Name: "mock"}, relay: "http://localhost", epochAt: time.Now(), epochWait: time.Hour}
				why := ""
				m.prover = m.newProver(func(_ string, v map[string]any) { why = text(v["why"]) })
				m.prover.VSK = []byte{1}
				calls := 0
				m.prover.Allowed = func() (bool, string) { calls++; return false, "" }
				poll := func(pause time.Duration, failed, held bool) {
					t.Helper()
					time.Sleep(pause)
					down.Store(failed)
					raw := "{}"
					if failed && source == "journal" {
						raw = "broken"
					}
					if err := os.WriteFile(m.journalPath(), []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
					why = ""
					before := calls
					if err := m.pass(); (err != nil) != failed {
						t.Fatalf("pass: %v", err)
					}
					if held && (calls != before || !strings.Contains(why, source)) || !held && m.prover.Hold() != "" {
						t.Errorf("failed=%v after %v, proof calls %d to %d, reason %q", failed, pause, before, calls, why)
					}
				}
				poll(0, true, false)
				poll(119*time.Second, true, false)
				poll(time.Second, false, false)
				poll(time.Second, true, false)
				poll(120*time.Second, true, true)
				m.mainnetWork = false
				if why := m.prover.Hold(); why != "" {
					t.Errorf("judge held: %s", why)
				}
				m.mainnetWork = true
				before := calls
				poll(time.Second, false, false)
				if calls != before+1 {
					t.Error("empty queue did not restore proof admission")
				}
			})
		})
	}
}
