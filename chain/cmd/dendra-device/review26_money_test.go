package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettleAfterDeletingSavedAnswer(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	jid, printed := killDeviceAt(t, c, f, "verified", base)
	if !strings.Contains(printed, crashAnswer) || len(f.broadcasts) != 1 || f.job(jid).state != "open" {
		t.Fatalf("expected an answer before settlement, got %q with %d broadcasts in state %q", printed, len(f.broadcasts), f.job(jid).state)
	}
	assertPrivateAnswer(t, c.home, jid)
	if err := os.Remove(filepath.Join(c.home, jid+".answer")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.home, jid+".delivery.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delivery should already be gone: %v", err)
	}
	clear(f.results)
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	for i := range 2 {
		var stdout, stderr bytes.Buffer
		code := run(args, crashEnv(c, &stdout, &stderr, settleNetwork(f)))
		if spent := 5*udndrPerDNDR - f.balance(addr); code != 0 || f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || spent != 1800 {
			t.Fatalf("settle attempt %d: status %d, state %q, broadcasts %d, spent %d udndr, stderr %q",
				i+1, code, f.job(jid).state, len(f.broadcasts), spent, &stderr)
		}
		if i == 1 && !strings.Contains(stdout.String(), "nothing sent") {
			t.Fatalf("repeat settle: %q", &stdout)
		}
	}
}

func TestSettleLegacyOpeningWithSavedAnswer(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	jid, _ := killDeviceAt(t, c, f, "verified", base)
	assertPrivateAnswer(t, c.home, jid)
	path := filepath.Join(c.home, "journal.log")
	var lines []string
	for _, line := range crashJournal(t, path) {
		if strings.Contains(line, " "+jid+" verified-saved ") {
			continue
		}
		if strings.Contains(line, " "+jid+" opening ") {
			line = strings.Replace(line, " client="+addr, "", 1)
		}
		lines = append(lines, line)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	clear(f.results)
	opening := f.broadcasts[0]
	blockPath := fmt.Sprintf("/cosmos/base/tendermint/v1beta1/blocks/%d", opening.height)
	serve := settleNetwork(f)
	var blockTxs [][]byte
	rt := memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/rest") {
		case txRoute + "/" + opening.hash:
			jsonOut(w, http.StatusOK, map[string]any{"tx_response": map[string]any{"txhash": opening.hash, "code": opening.code, "height": opening.height}})
		case blockPath:
			jsonOut(w, http.StatusOK, map[string]any{"block": map[string]any{
				"header": map[string]any{"height": opening.height}, "data": map[string]any{"txs": blockTxs},
			}})
		default:
			serve(w, r)
		}
	})
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	var out, stderr bytes.Buffer
	if code := run(args, crashEnv(c, &out, &stderr, rt)); code == 0 || out.Len() != 0 || len(f.broadcasts) != 1 ||
		!strings.Contains(stderr.String(), "no transaction matching the hash") {
		t.Fatalf("settle without proof: status %d, stdout %q, broadcasts %d, stderr %q", code, &out, len(f.broadcasts), &stderr)
	}
	blockTxs = [][]byte{opening.raw}
	stderr.Reset()
	if code := run(args, crashEnv(c, &out, &stderr, rt)); code != 0 || !strings.Contains(out.String(), crashAnswer) ||
		f.job(jid).state != "open+paid" || len(f.broadcasts) != 2 || 5*udndrPerDNDR-f.balance(addr) != 1800 {
		t.Fatalf("settle with proof: status %d, stdout %q, broadcasts %d, stderr %q", code, &out, len(f.broadcasts), &stderr)
	}
}

func TestSettleDoesNotTrustAmbiguousVerificationWithoutFiles(t *testing.T) {
	c, f, addr, base := crashDevice(t)
	code, msg := askWithOutputFault(t, c, f, base, io.Discard, func(jid string) {
		if err := os.Mkdir(filepath.Join(c.home, jid+".answer"), 0700); err != nil {
			t.Fatal(err)
		}
	})
	if code == 0 || !strings.Contains(msg, "Standard output is not a terminal") || len(f.broadcasts) != 1 {
		t.Fatalf("ask status %d, broadcasts %d, stderr %q", code, len(f.broadcasts), msg)
	}
	jid := openedJob(t, c)
	path := filepath.Join(c.home, "journal.log")
	j := &journal{path: path, now: time.Now}
	if err := j.note(jid, "verified", "miner1"); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".answer", ".delivery.json"} {
		if err := os.Remove(filepath.Join(c.home, jid+suffix)); err != nil {
			t.Fatal(err)
		}
	}
	clear(f.results)
	args := append(append([]string{"settle", "--timeout", "2s"}, base...), jid)
	var stderr bytes.Buffer
	balance := f.balance(addr)
	code = run(args, crashEnv(c, io.Discard, &stderr, settleNetwork(f)))
	msg = stderr.String()
	if code == 0 || f.job(jid).state != "open" || len(f.broadcasts) != 1 || f.balance(addr) != balance ||
		!strings.Contains(msg, jid+".delivery.json") || !strings.Contains(msg, "Expected a saved or displayed verified answer") ||
		!strings.Contains(msg, "restore") || !strings.Contains(msg, "ask the miner") || !strings.Contains(msg, "settle-semantic") ||
		!strings.Contains(msg, "nothing sent") {
		t.Fatalf("settle with ambiguous evidence: status %d, broadcasts %d, stderr %q", code, len(f.broadcasts), msg)
	}
}
