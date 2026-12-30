package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
	"github.com/stretchr/testify/require"
)

func waitingWorker(t *testing.T) (*workload, string) {
	t.Helper()
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	j := &workloadobs.Job{JobID: "w0123456789abcdef0123456789abcdef", Fee: 100, Time: w.now(), MinerID: "primary", HTTPStatus: 202, Stages: map[string]workloadobs.Stage{}}
	s := state{Version: 5, Address: testAddress, Day: "2026-12-01", Slots: map[int]jobSlot{0: {Active: j, Pending: j.JobID, Reservation: 128, Journal: "0123456789abcdef0123456789abcdef"}}}
	require.NoError(t, saveState(path, s))
	return w, path
}

func TestPaymentPollAfterMissedCommit(t *testing.T) {
	for _, mode := range []string{"late index", "another miner", "wrong height", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			w, path := waitingWorker(t)
			s, err := loadWorker(path, 0)
			require.NoError(t, err)
			j := s.Active
			w.commitHead = 41
			w.commitPolledAt = time.Now().Add(time.Hour)
			w.commitJobs = map[string]bool{}
			base := w.http.Transport
			probes, reads := 0, 0
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(r.URL.Path, "/commit"):
					probes++
					require.Equal(t, "41", r.Header.Get("x-cosmos-block-height"))
					out.Header().Set("x-cosmos-block-height", "41")
					key := j.JobID + "__primary"
					switch mode {
					case "another miner":
						key = j.JobID + "__secondary"
					case "wrong height":
						out.Header().Set("x-cosmos-block-height", "42")
					case "unreadable":
						out.WriteHeader(503)
					}
					fmt.Fprintf(out, `{"commit":[{"job_id":%q}],"pagination":{}}`, key)
				case strings.HasSuffix(r.URL.Path, "/reconcile"):
					reads++
					out.WriteHeader(202)
					fmt.Fprint(out, `{"status":"waiting for primary answer"}`)
				default:
					return base.RoundTrip(r)
				}
				return out.Result(), nil
			})
			// Each tick is consumed before the question timer can fire.
			questions := make(chan time.Time)
			ticks := make(chan time.Time)
			go func() { ticks <- time.Now(); ticks <- time.Now(); close(questions) }()
			require.NoError(t, w.waitWorker(t.Context(), 0, questions, ticks))
			require.Equal(t, 1, probes)
			want := 0
			if mode == "late index" {
				want = 1
			}
			require.Equal(t, want, reads)
		})
	}
}

type paymentBody struct {
	io.ReadCloser
	w *workload
	t *testing.T
}

func (b paymentBody) Read(p []byte) (int, error) {
	if !b.w.mu.TryLock() {
		b.t.Error("slow receipt body holds the checkpoint lock")
	} else {
		b.w.mu.Unlock()
	}
	return b.ReadCloser.Read(p)
}

func TestPendingAnswerDoesNotBlockOtherPayments(t *testing.T) {
	for _, mode := range []string{"other worker", "changed reservation", "removed checkpoint", "balance lost", "balance lost while waiting", "debits lost while waiting", "bad waiting reply"} {
		t.Run(mode, func(t *testing.T) {
			w, path := waitingWorker(t)
			base := w.http.Transport
			called := false
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "/balances/") && (mode == "balance lost" || mode == "balance lost while waiting" && called) {
					return nil, fmt.Errorf("balance unavailable")
				}
				if !strings.HasSuffix(r.URL.Path, "/reconcile") {
					// Another worker may have spent while the gateway waited: the debits are read again.
					if called && mode == "debits lost while waiting" && !strings.Contains(r.URL.Path, "/balances/") {
						return nil, fmt.Errorf("debits unavailable")
					}
					return base.RoundTrip(r)
				}
				called = true
				if !w.mu.TryLock() {
					t.Error("one slow answer holds the checkpoint lock")
				} else {
					defer w.mu.Unlock()
				}
				s, err := loadWorker(path, 0)
				require.NoError(t, err)
				switch mode {
				case "other worker":
					s.Next = 17
				case "changed reservation":
					s.Reservation++
				case "removed checkpoint":
					require.NoError(t, os.Rename(path, path+".saved"))
				}
				if mode != "removed checkpoint" {
					require.NoError(t, saveState(path, s))
				}
				out := httptest.NewRecorder()
				out.WriteHeader(202)
				fmt.Fprint(out, `{"status":"waiting for primary answer"}`)
				if mode == "bad waiting reply" {
					fmt.Fprint(out, "broken")
				}
				resp := out.Result()
				resp.Body = paymentBody{resp.Body, w, t}
				return resp, nil
			})
			_, err := w.stepTurn(t.Context(), 0, true)
			if strings.Contains(mode, " lost") {
				require.Equal(t, strings.HasSuffix(mode, "while waiting"), called)
				require.Equal(t, called, err != nil, err)
				s, loadErr := loadWorker(path, 0)
				require.NoError(t, loadErr)
				require.Zero(t, s.Active.RecoveryReads)
				require.Equal(t, int64(128), s.Reservation)
				return
			}
			require.True(t, called)
			if mode == "other worker" {
				require.NoError(t, err)
				s, err := loadWorker(path, 0)
				require.NoError(t, err)
				require.Equal(t, 17, s.Next)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestPrivateWaitAndHoldMessages(t *testing.T) {
	w, path := waitingWorker(t)
	s, err := loadWorker(path, 0)
	require.NoError(t, err)
	j := s.Active
	j.Time = w.now().Add(-75 * time.Second)
	for _, status := range []string{"waiting for primary answer", "job active", "signer active", "opening receipt unavailable", ""} {
		out := httptest.NewRecorder()
		out.WriteHeader(202)
		fmt.Fprintf(out, `{"status":%q}`, status)
		w.decodeReply(j, out.Result())
		require.False(t, j.GatewayReceipt)
		require.Nil(t, j.FinishedAt)
		if status == "" {
			require.Contains(t, j.Error, "missing")
		} else {
			require.Equal(t, "HTTP 202: "+status, j.Error)
		}
	}
	why := w.decide(&s, 10000, 100)
	require.Contains(t, why, j.JobID)
	require.NotContains(t, why, "alert")
	s.SettlementHold = "journal miner differs from the first committee seat"
	why = w.decide(&s, 10000, 100)
	for _, part := range []string{"alert:", j.JobID, "1m15s", s.SettlementHold, "check"} {
		require.Contains(t, why, part)
	}
}
