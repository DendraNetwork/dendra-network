package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// An exclusive directory claim survives a process or container restart. Reconciliation
// can claim a missing ID too: a late POST for that ID can then never reach the signer.
type workloadReply struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}
type replyBuffer struct {
	ran bool
	http.ResponseWriter
	code      int
	body      bytes.Buffer
	oversized bool
}

func (b *replyBuffer) Unwrap() http.ResponseWriter { return b.ResponseWriter }
func (b *replyBuffer) WriteHeader(code int)        { b.code = code }
func (b *replyBuffer) Write(p []byte) (int, error) {
	if b.body.Len()+len(p) > 1<<20 {
		b.oversized = true
		return len(p), nil
	}
	return b.body.Write(p)
}
func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func storeReply(dir string, reply workloadReply) error {
	return storeJournalJSON(dir, "reply", reply)
}

func storeJournalJSON(dir, name string, value any) error {
	return storeJSON(dir, name, value, 0600)
}

func storeJSON(dir, name string, value any, mode os.FileMode) error {
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if mode != 0600 { // the mode it was made with
		if err = f.Chmod(mode); err != nil {
			f.Close()
			return err
		}
	}
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// A crash before rename can leave a private key or an answer in a temporary
// file. The same journal lock excludes a writer while acknowledging a job.
func acknowledgeWorkload(dir string) error {
	if err := storeReply(dir, workloadReply{410, json.RawMessage(`{"status":"acknowledged","closed":true}`)}); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".writing-") || strings.HasPrefix(entry.Name(), "reply-") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return syncDirectory(dir)
}

func unsentReply(id string) workloadReply {
	body, _ := json.Marshal(map[string]any{"workload": workloadReceipt{JobID: id, Refused: true, Unsent: true, Message: "interrupted before gateway dispatch"}, "error": map[string]string{"code": "dispatch_cancelled"}})
	return workloadReply{409, body}
}

// The journal lock serializes claims. Publish a directory with its first
// receipt already durable, so a crash before preflight certifies no broadcast.
func claimWorkload(root, dir, id string) error {
	if _, err := os.Lstat(dir); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	staging, err := os.MkdirTemp(root, "claim-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err = storeReply(staging, unsentReply(id)); err != nil {
		return err
	}
	if err = os.Rename(staging, dir); err != nil {
		return err
	}
	return syncDirectory(root)
}

// Only the authenticated private listener enters this handler. The result is a
// crash-recovery spool. Acknowledgement removes the body after the database commit.
func (g *gateway) workloadRequest(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(r) {
		g.writeJSON(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	root := filepath.Join(g.cfg.homeDir, "workload-receipts")
	generation, err := journalGeneration(root)
	if err != nil {
		g.writeJSON(w, 503, map[string]string{"error": "private journal unavailable"})
		return
	}
	if r.URL.Path == "/internal/workload/identity" {
		g.writeJSON(w, 200, map[string]string{"generation": generation})
		return
	}
	if r.Header.Get("X-Dendra-Journal") != generation {
		g.writeJSON(w, 412, map[string]string{"error": "private journal changed"})
		return
	}
	id := r.Header.Get("X-Dendra-Job")
	if !workloadID.MatchString(id) {
		g.writeJSON(w, 400, map[string]string{"error": "invalid workload ID"})
		return
	}
	dir := filepath.Join(root, id)
	path := filepath.Join(dir, "reply")
	failure := func() { g.writeJSON(w, 503, map[string]string{"error": "workload receipt unavailable"}) }
	// A settle or reconcile refusal keeps its status and error, and adds its cause.
	refuse := func(step string, err error) {
		reason := step + ": " + err.Error()
		g.payer.logf("job %s: %s %s", id, r.URL.Path, reason)
		g.writeJSON(w, 503, map[string]string{"error": "workload receipt unavailable", "reason": reason})
	}
	lock, busy, err := shareWorkloadJournal(root)
	if err != nil {
		failure()
		return
	}
	if busy {
		g.writeJSON(w, 202, map[string]string{"status": "signer active"})
		return
	}
	defer lock.Close()
	// Claim and take the job lock together, before reconciliation can certify an unsent job.
	gate, err := lockWorkloadBudget(root)
	if err != nil {
		failure()
		return
	}
	if r.URL.Path == "/internal/workload/declare" || r.URL.Path == "/internal/workload/settle" && r.Header.Get("X-Dendra-Legacy-Cutoff") != "" {
		if _, err := os.Stat(dir); err != nil {
			gate.Close()
			g.writeJSON(w, http.StatusAccepted, map[string]string{"status": "opening receipt unavailable"})
			return
		}
	}
	claimErr := claimWorkload(root, dir, id)
	if claimErr != nil && !errors.Is(claimErr, os.ErrExist) {
		gate.Close()
		failure()
		return
	}
	jobLock, busy, err := lockWorkloadJournal(dir)
	gate.Close()
	if err != nil {
		failure()
		return
	}
	if busy {
		g.writeJSON(w, 202, map[string]string{"status": "job active"})
		return
	}
	defer jobLock.Close()
	if r.URL.Path == "/internal/workload/ack" {
		if claimErr == nil {
			failure()
			return
		}
		if err := acknowledgeWorkload(dir); err != nil {
			failure()
			return
		}
		g.writeJSON(w, 200, map[string]string{"status": "acknowledged"})
		return
	}
	if r.URL.Path == "/internal/workload/declare" {
		g.workloadDeclaration(w, r, root, dir, id)
		return
	}
	if errors.Is(claimErr, os.ErrExist) {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			g.writeJSON(w, 410, map[string]any{"workload": workloadReceipt{JobID: id, Interrupted: true, Message: "private gateway interrupted during dispatch"}, "error": map[string]string{"code": "dispatch_interrupted"}})
			return
		}
		var prior privateJournalEntry
		if err != nil || json.Unmarshal(raw, &prior) != nil || prior.Status < 200 || prior.Status > 599 || len(prior.Body) == 0 {
			failure()
			return
		}
		if prior.Pending == nil && (r.URL.Path == "/internal/workload/reconcile" || r.URL.Path == "/internal/workload/settle") {
			prior.workloadReply, err = g.recoverSettlement(dir, id, prior.workloadReply)
			if err != nil {
				refuse("settlement recovery", err)
				return
			}
		}
		if r.URL.Path == "/internal/workload/settle" {
			if r.Header.Get("X-Dendra-Gas") != strconv.FormatInt(g.cfg.gasReserve, 10) {
				refuse("gas reservation", fmt.Errorf("X-Dendra-Gas %q, required %d", r.Header.Get("X-Dendra-Gas"), g.cfg.gasReserve))
				return
			}
			until, err := strconv.ParseInt(r.Header.Get("X-Dendra-Settlement-Until"), 10, 64)
			if err != nil || until < 1 {
				refuse("authorization", fmt.Errorf("X-Dendra-Settlement-Until %q, required a height of 1 or more", r.Header.Get("X-Dendra-Settlement-Until")))
				return
			}
			var reply workloadReply
			switch {
			case r.Header.Get("X-Dendra-Legacy-Cutoff") != "":
				reply, err = g.settleAcknowledged(r, dir, id, prior, until)
			case prior.Pending != nil:
				reply, err = g.resumeWorkload(r, dir, id, prior.Pending, until)
			default:
				reply, err = g.retrySettlement(dir, id, prior.workloadReply, until)
			}
			if errors.Is(err, errJournalMiner) {
				g.payer.logf("job %s: %s", id, err)
				g.writeJSON(w, 422, map[string]string{"error": err.Error()})
				return
			}
			if err != nil {
				refuse("settlement", err)
				return
			}
			g.writeJSON(w, reply.Status, reply.Body)
			return
		}
		if prior.Pending != nil {
			if r.Header.Get("X-Dendra-Read-Only") == "1" {
				g.writeJSON(w, http.StatusAccepted, waitingReply().Body)
				return
			}
			reply, err := g.resumeWorkload(r, dir, id, prior.Pending, 0)
			if err != nil {
				refuse("resume", err)
				return
			}
			g.writeJSON(w, reply.Status, reply.Body)
			return
		}

		if err := releaseRefusedReservation(root, id, prior.workloadReply); err != nil {
			failure()
			return
		}
		g.writeJSON(w, prior.Status, prior.Body)
		return
	}
	var reply workloadReply
	if r.URL.Path == "/internal/workload/reconcile" || r.URL.Path == "/internal/workload/settle" {
		reply = unsentReply(id)
	} else {
		buf := &replyBuffer{ResponseWriter: w, code: 200}
		g.handlePost(buf, r, workloadPath)
		if buf.oversized || !json.Valid(buf.body.Bytes()) {
			failure()
			return
		}
		reply = workloadReply{buf.code, buf.body.Bytes()}
		if reply.Status == 202 {
			waiting := waitingReply()
			g.writeJSON(w, waiting.Status, waiting.Body)
			return
		}
		if !buf.ran {
			var detail struct{ Error string }
			_ = json.Unmarshal(reply.Body, &detail)
			reason := detail.Error
			if reason == "" {
				reason = "private request rejected before dispatch"
			}
			reply.Status = 409
			reply.Body, _ = json.Marshal(map[string]any{"workload": workloadReceipt{JobID: id, Refused: true, Unsent: true, Message: reason}, "error": map[string]string{"code": "preflight_refused"}})
		}
	}
	if storeReply(dir, reply) != nil || releaseRefusedReservation(root, id, reply) != nil {
		failure()
		return
	}
	g.writeJSON(w, reply.Status, reply.Body)
}

// A replacement volume cannot certify that an older generation never saw a request.
func journalGeneration(root string) (string, error) {
	path := filepath.Join(root, "generation")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if err = os.MkdirAll(root, 0700); err != nil {
			return "", err
		}
		if err = syncDirectory(filepath.Dir(root)); err != nil {
			return "", err
		}
		var serial [16]byte
		if _, err = rand.Read(serial[:]); err != nil {
			return "", err
		}
		f, err := os.CreateTemp(root, "identity-")
		if err != nil {
			return "", err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(hex.EncodeToString(serial[:]))
		if err == nil {
			err = f.Sync()
		}
		ce := f.Close()
		if err != nil {
			return "", err
		}
		if ce != nil {
			return "", ce
		}
		if err = os.Link(f.Name(), path); err != nil && !os.IsExist(err) {
			return "", err
		}
		if err = syncDirectory(root); err != nil {
			return "", err
		}
		if raw, err = os.ReadFile(path); err != nil {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	id := string(raw)
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", errors.New("invalid journal generation")
	}
	return id, nil
}
