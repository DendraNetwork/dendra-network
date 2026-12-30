package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKitMemoryTiming(t *testing.T) {
	w := kitHost(t, "memtest.py")
	lib := filepath.Join(w.dir, "card.so")
	mustRun(t, "../dendra-miner", "cc", "-shared", "-fPIC", "-o", lib, "testdata/kit_cuda.c")
	// The driver has 12 MiB above the reserve. Sample two of three blocks on a controlled clock.
	const exercise = `
import itertools, memtest, sys
card = memtest.Cuda(sys.argv[1], "GPU-00000000-0000-0000-0000-000000000001")
memtest.time.monotonic = itertools.count(0, int(sys.argv[2])).__next__
result = memtest.exercise(card, card.free, chunk=4194304, alarm=print)
print(result["state"], result.get("reason", ""))
`
	for _, tc := range []struct{ tick, want string }{
		{"1", "34\npassed"},
		{"1000", "1600\npassed"},
		{"0", "30\nnot_read budget"},
	} {
		dir := filepath.Join(w.repo, "deploy/mainnet-miner")
		got := mustRun(t, dir, "python3", "-B", "-c", exercise, lib, tc.tick)
		if got != tc.want {
			t.Errorf("clock step %s gave %q, want %q", tc.tick, got, tc.want)
		}
	}
}

func TestKitMemoryRestart(t *testing.T) {
	w := kitHost(t, "memtest.py", "memtest_run.py")
	writeTree(t, w.repo, "1", "fixture\n")
	const report = "dendra-miner.conf.hardware/report"
	if err := os.MkdirAll(filepath.Join(w.dir, report), 0700); err != nil {
		t.Fatal(err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	w.write("worker", strings.Repeat("a", 64)+"\n")
	w.write("docker", `#!/bin/sh
case "$*" in
	*"memory-check=1") cat worker ;;
	*) echo "$*" >> actions ;;
esac
`)
	w.write(".kit-update.pending", "busy")
	for _, tc := range []struct{ boot, want string }{
		{strings.TrimSpace(string(boot)), "interrupted"},
		{"previous-boot", "crashed_before"},
	} {
		w.write("actions", "")
		w.write("memtest.window", `{"started":true,"serving":true,"worker":"test-worker","fp":"card",`+
			`"version":1,"boot":"`+tc.boot+`"}`)
		w.memoryVisit(0)
		if err := os.Remove(filepath.Join(w.dir, ".kit-update.pending")); err != nil {
			t.Fatal(err)
		}
		if tc.want == "crashed_before" {
			w.memoryVisit(0)
		}
		var doc struct {
			Results map[string]struct{ State, Reason string }
		}
		if err := json.Unmarshal([]byte(w.read(report+"/result.json")), &doc); err != nil {
			t.Fatal(err)
		}
		if r := doc.Results["card"]; r.State != "not_read" || r.Reason != tc.want {
			t.Errorf("recovered %+v, want %s", r, tc.want)
		}
		if got := w.read("actions"); got != "rm -f "+w.read("worker") {
			t.Errorf("recovery should only remove the worker, got %q", got)
		}
		if _, err := os.Stat(filepath.Join(w.dir, "memtest.window")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("recovery left the memory check pending")
		}
		w.write(".kit-update.pending", "busy")
	}
}

func TestKitCutCheckout(t *testing.T) {
	w := kitRepairHost(t)
	w.write(".env", repairSettings)
	git := func(args ...string) string {
		t.Helper()
		return mustRun(t, w.repo, "git", args...)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(w.repo, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	from := git("rev-parse", "HEAD")
	writeTree(t, w.repo, "22", "new signers\n")
	write("docker/CONSENSUS_EPOCH", "17\n")
	write("added", "candidate\n")
	git("add", ".")
	git("commit", "-qm", "candidate")
	to := git("rev-parse", "HEAD")
	// The index and some files made it to the candidate before HEAD could move.
	git("update-ref", "HEAD", from)
	pending := "from=" + from + "\ncandidate_commit=" + to + "\ncandidate=v1.0.1\nphase=install\n"
	w.write(".kit-update.pending", pending)
	write("docker/KIT_VERSION", "2")
	write("docker/CONSENSUS_EPOCH", "\x00\x00\x00")
	write("docker/RELEASE_SIGNERS", "owner edit\n")
	write("added", "candidate\n")
	w.kitCommand(2, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
	if got := git("status", "--porcelain"); got != "M docker/RELEASE_SIGNERS" {
		t.Errorf("checkout left %q, want only the owner's edit", got)
	}
	data, err := os.ReadFile(filepath.Join(w.repo, "docker/RELEASE_SIGNERS"))
	if err != nil || string(data) != "owner edit\n" {
		t.Fatalf("lost local edit %q (%v)", data, err)
	}
	if git("rev-parse", "HEAD") != from || w.read(".kit-update.pending") != pending || w.read("attempts") != "" {
		t.Fatal("card maintenance advanced an interrupted release")
	}
}

func TestKitReturningCard(t *testing.T) {
	w := kitRepairHost(t)
	install := filepath.Join(w.repo, "deploy/mainnet-miner/install.sh")
	const record = `printf '%s\n' "$DENDRA_CARD_INVENTORY" >> "$WORLD/visits"`
	if err := os.WriteFile(install, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	mustRun(t, w.repo, "git", "commit", "-qam", "record card visits")
	mustRun(t, w.repo, "git", "tag", "v1.0.1")
	settings := strings.Replace(repairSettings, "v1.0.0", "v1.0.1", 1) +
		"DENDRA_CARDS_AGREED=all\nDENDRA_SLOT_CARDS=GPU-aa,GPU-bb\nDENDRA_GPU_UUID=GPU-aa\n"
	w.write(".env", settings)
	if err := os.MkdirAll(filepath.Join(w.dir, "gpu/1"), 0700); err != nil {
		t.Fatal(err)
	}
	w.write("gpu/1/.env", "DENDRA_GPU_UUID=GPU-bb\n")
	w.write("docker", `#!/bin/sh
case "$*" in
	"ps "*"service=miner"*) echo 'aaaaaaaaaaaa dendra-miner-mainnet' ;;
esac
`)
	w.write("nvidia-smi", `#!/bin/sh
case "$1" in
	-L) cat "$WORLD/list" ;;
	--query-gpu=uuid,memory.total) cat "$WORLD/memory" ;;
esac
`)
	visit := func(want string) {
		t.Helper()
		w.kitCommand(0, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--check-cards")
		if got := w.read("visits"); got != want || w.read(".env") != settings {
			t.Fatalf("installer saw %q, want %q with unchanged slot bindings", got, want)
		}
	}
	w.write("list", "GPU 0: One (UUID: GPU-aa)\n")
	w.write("memory", "GPU-aa, 16000\n")
	const first = "0 GPU-aa 16000\n"
	visit(first)
	w.write("gpu/1/.card-slot-paused", "GPU-bb\n")
	visit(first)
	// The driver reordered both devices when the second card came back.
	w.write("list", "GPU 0: Two (UUID: GPU-bb)\nGPU 1: One (UUID: GPU-aa)\n")
	w.write("memory", "GPU-aa, 16000\nGPU-bb, 12000\n")
	visit(first + "0 GPU-bb 12000\n1 GPU-aa 16000\n")
}

func TestKitResumePlan(t *testing.T) {
	w := kitRepairHost(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	key := newTestKey(t, w.dir, "installed")
	other := newTestKey(t, w.dir, "other")
	signers := signersLine("kit@example.com", "git", key) + "\n"
	git := func(args ...string) string {
		t.Helper()
		return mustRun(t, w.repo, "git", args...)
	}
	writeTree(t, w.repo, "2", signers)
	git("commit", "-qam", "installed")
	git("branch", "kit-before-update")
	from := git("rev-parse", "HEAD")
	writeTree(t, w.repo, "3", signers)
	git("commit", "-qam", "checked out but not installed")
	to := git("rev-parse", "HEAD")
	for tag, signer := range map[string]testKey{"v1.2.3": key, "v1.2.4": other} {
		git("-c", "gpg.format=ssh", "-c", "user.signingkey="+signer.File, "tag", "-sm", "release", tag)
	}
	w.write("kit-update.schedule", "scheduler=package\n")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(signers)))
	w.write(".env", "DENDRA_NETWORK=mainnet\nDENDRA_RELEASE_SIGNERS_SHA256="+digest+"\n")
	plan := func(tag string, code int) {
		t.Helper()
		marker := "phase=install\noriginal_args=--network mainnet --judge off\ncandidate=" + tag +
			"\ncandidate_commit=" + to + "\nfrom=" + from + "\n"
		w.write(".kit-update.pending", marker)
		w.kitCommand(code, "kit_update.sh", "--dir", filepath.Dir(w.dir), "--plan")
		if w.read(".kit-update.pending") != marker || git("rev-parse", "HEAD") != to || w.read("attempts") != "" {
			t.Fatal("planning an interrupted update changed the installation")
		}
	}
	plan("v1.2.4", 2)
	plan("v1.2.3", 0)
	git("branch", "-f", "kit-before-update", "v1.0.0")
	plan("v1.2.3", 2)
}
