package main

// The move and its judgement, as kit_update.sh makes them: the tree the clone leaves kept on the branch
// kit-before-update, the marker written before the checkout, the recorded join replayed from the new
// tree, and the miner's heartbeat awaited within a bound; a failed join or no heartbeat brings the clone
// back and replays the join from there. A refusal of the new kit that is a decision of the network (no
// usable GPU below the judge floor) is not rolled back: the miner is stopped and the exit is printed.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (r *runner) move() *outcome {
	if !r.git("branch", "-f", "kit-before-update", r.head).ok() {
		return r.refuse("move", "the tree the clone leaves could not be kept on kit-before-update.")
	}
	m := [][2]string{
		{"candidate", r.cand}, {"candidate_commit", r.candCommit}, {"from", r.head}, {"branch", r.branch},
		{"signers_record", r.sigRec}, {"signers_new", r.rot.NewSHA}, {"rotation", r.rot.Kind},
		{"written", r.now().UTC().Format("2006-01-02T15:04:05Z")},
	}
	if r.afterUpgrade != "" {
		m = append(m, [2]string{"after_upgrade", r.afterUpgrade})
	}
	if err := writeMarker(r.k.pending(), m); err != nil {
		os.Remove(r.k.pending())
		return r.refuse("move", fmt.Sprintf("the marker %s could not be written: an interrupted update could not be finished by the next run.", r.k.pending()))
	}
	if co := r.git("checkout", "-q", "--detach", "refs/tags/"+r.cand); !co.ok() {
		os.Remove(r.k.pending())
		return r.refuse("move", fmt.Sprintf("the tree of %s would overwrite files git does not track, or cannot be checked out. git said: %s", r.cand, firstLines(co.both(), 4)))
	}
	if r.git("rev-parse", "-q", "--verify", "HEAD").text() != r.candCommit {
		return r.failed("move", fmt.Sprintf("the clone is not on %s after the checkout (the marker %s stays: the next run brings the clone back).", r.candCommit, r.k.pending()))
	}
	r.say(fmt.Sprintf("[updater] the clone sits on %s. Replaying the recorded join.", r.cand))
	return r.replayAndJudge()
}

// runRerun runs the recorded join in the clone. The line passed the closed alphabet of readRerun, so a
// shell reads it as its words; a shell is needed for the CONFIG_URL= prefix deploy/join.sh writes.
func (r *runner) runRerun() int {
	c := runCmdStream(r.k.Repo, r.stdout, r.logPath, "bash", "-c", r.rerunLine())
	return c
}

func (r *runner) recordSigners(sha string) {
	if sha != "" {
		r.k.set("DENDRA_RELEASE_SIGNERS_SHA256", sha, false)
	} else {
		r.k.set("DENDRA_RELEASE_SIGNERS_SHA256", "", true)
	}
}

func (r *runner) history(result string) {
	from := r.tagNow
	if from == "" {
		from = r.head
	}
	r.st.History = append(r.st.History, updateRecord{From: from, To: r.cand, At: r.now().UTC(), Result: result})
	switch result {
	case "updated", "refused-by-decision":
		// The clone sits on the verified candidate now.
		r.st.Current = &currentRelease{Tag: r.cand, Obj: r.candObj, Commit: r.candCommit}
	case "rolled-back":
		r.st.Current = nil
	}
}

func (r *runner) replayAndJudge() *outcome {
	if r.rot.Kind != "" {
		r.recordSigners(r.rot.NewSHA)
		r.say(fmt.Sprintf("[updater] the kit's signers record now names the rotated file (%s); the join verifies with it.", r.rot.NewSHA))
	}
	decision := r.readDecision()
	since := r.now().Unix()
	jrc := r.runRerun()
	r.say(fmt.Sprintf("[updater] the recorded join exited %d.", jrc))
	switch jrc {
	case 0, 3:
		switch hb := r.waitHeartbeat(since); hb {
		case "fresh":
			os.Remove(r.k.pending())
			r.history("updated")
			return r.done("updated", fmt.Sprintf("updated to %s: the miner wrote its heartbeat after the restart. Done.", r.cand))
		case "unread":
			if jrc == 0 {
				os.Remove(r.k.pending())
				r.history("updated")
				return r.done("updated", fmt.Sprintf("updated to %s: the join reported the miner healthy; its heartbeat file was not read from here (docker missing on this host, or no status file), so that reading is not measured. Done.", r.cand))
			}
			return r.rollback("the join did not measure the miner (exit 3) and its heartbeat could not be read within the bound")
		default:
			return r.rollback(fmt.Sprintf("no heartbeat from the miner within %d s of the restart (join exit %d)", int(r.hbWait().Seconds()), jrc))
		}
	case 2:
		if decision {
			os.Remove(r.k.pending())
			r.history("refused-by-decision")
			r.say(fmt.Sprintf("[updater] the new kit refuses this machine on a decision of the network, not on a failure: deploy/hw_probe.sh --role of %s says refused (no usable GPU below the judge floor). The previous tree is not restored, since it would mine where the network ends mining.", r.cand))
			r.say(fmt.Sprintf("[updater] exit procedure (keeps your stake): read  bash %s/exit-miner.sh --help  then run it; the bond is returned by the exit.", r.k.Dir))
			r.stopSlots()
			return &outcome{codeRefused, "decision", "the new kit refuses this machine on a decision of the network"}
		}
		return r.rollback("the join refused on the new tree (exit 2)")
	}
	return r.rollback(fmt.Sprintf("the join failed on the new tree (exit %d)", jrc))
}

// rollback brings the clone back to kit-before-update and replays the join from it: exit 1 always.
func (r *runner) rollback(why string) *outcome {
	r.say(fmt.Sprintf("[updater] %s: going back to kit-before-update (%s).", why, r.head))
	// The branch by its full name: a tag kit-before-update, which a forge account can publish and a
	// clone receives, would make the short name ambiguous, and git refuses an ambiguous start point.
	if r.branch != "" {
		r.git("checkout", "-q", "-B", r.branch, "refs/heads/kit-before-update")
	} else {
		r.git("checkout", "-q", "--detach", "refs/heads/kit-before-update")
	}
	if r.git("rev-parse", "-q", "--verify", "HEAD").text() != r.head {
		r.history("rollback-failed")
		return r.failed("rollback", fmt.Sprintf("the rollback did not put the clone back on %s (the marker %s stays, and the next run tries again): git checkout kit-before-update by hand, then %s", r.head, r.k.pending(), r.rr.Line))
	}
	if r.rot.Kind != "" {
		r.recordSigners(r.sigRec)
		rec := r.sigRec
		if rec == "" {
			rec = "none"
		}
		r.say(fmt.Sprintf("[updater] the signers record of the kit is back to what it held before the rotation (%s).", rec))
	}
	os.Remove(r.k.pending())
	r.say("[updater] the previous tree is back. Replaying the recorded join from it.")
	// The previous tree is not ahead of the network: the option of the upgrade does not follow it back.
	r.afterUpgrade = ""
	rc := r.runRerun()
	r.history("rolled-back")
	r.say(fmt.Sprintf("[updater] rollback join exited %d. The update to %s failed and was undone; the kit runs its previous tree. Read %s, then update by hand when the cause is known.", rc, r.cand, r.logPath))
	return &outcome{codeFailed, "rolled-back", why}
}

// readDecision is kit_update.sh::read_decision: the first line of deploy/hw_probe.sh --role of the new
// tree, its whitespace dropped, reads refused. (The script takes the status of its pipeline's last
// command, so only the line decides; so does this.)
func (r *runner) readDecision() bool {
	p := filepath.Join(r.k.Repo, "deploy", "hw_probe.sh")
	if _, err := os.Stat(p); err != nil {
		return false
	}
	res := runCmd(r.k.Repo, nil, 10*time.Minute, "bash", p, "--role")
	line, _, _ := strings.Cut(string(res.Out), "\n")
	return strings.Join(strings.Fields(line), "") == "refused"
}

// heartbeatFresh is kit_update.sh::heartbeat_fresh: 0 written at or after since, 1 not yet, 3 unread.
func heartbeatFresh(project string, since int64) int {
	if !have("docker") {
		return 3
	}
	file := os.Getenv("DENDRA_STATUS_FILE")
	if file == "" {
		file = "/tmp/dendra-miner-status.json"
	}
	ps := runCmd("", nil, time.Minute, "docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=miner")
	cid, _, _ := strings.Cut(ps.text(), "\n")
	if !ps.ok() || cid == "" || strings.Contains(ps.text(), "\n") {
		return 1
	}
	// The Go miner (G73) answers its state document through its own verb, schema 1 with an RFC 3339
	// written_at; the Python kit's file is read where that verb gives no such document (a Python image
	// has no binary at that path).
	if g := runCmd("", nil, time.Minute, "docker", "exec", cid, goMinerBinary, "status", "--json"); g.ok() {
		if rc := statusWrittenSince(g.Out, since); rc != 3 {
			return rc
		}
	}
	ex := runCmd("", nil, time.Minute, "docker", "exec", cid, "cat", file)
	if !ex.ok() {
		return 1
	}
	return writtenAtSince(ex.Out, since)
}

// goMinerBinary is where the Go miner's image installs its binary (G73 design section 6.2, ENTRYPOINT).
const goMinerBinary = "/usr/local/bin/dendra-miner"

// statusWrittenSince reads the Go miner's state document (dendra-miner status --json, schema 1): 0 when
// written at or after since, 1 when older, 3 when the document is not one of schema 1 with a written_at in
// RFC 3339 (internal/status::Document of cmd/dendra-miner). An unread field is never taken as fresh.
func statusWrittenSince(doc []byte, since int64) int {
	var d struct {
		Schema    *int    `json:"schema"`
		WrittenAt *string `json:"written_at"`
	}
	if json.Unmarshal(doc, &d) != nil || d.Schema == nil || *d.Schema != 1 || d.WrittenAt == nil {
		return 3
	}
	at, err := time.Parse(time.RFC3339Nano, *d.WrittenAt)
	if err != nil {
		return 3
	}
	if at.Unix() >= since {
		return 0
	}
	return 1
}

// writtenAtSince reads written_at as the daemon's reader does (int() of the value, 0 when absent).
func writtenAtSince(doc []byte, since int64) int {
	var d map[string]json.RawMessage
	if json.Unmarshal(doc, &d) != nil || d == nil {
		return 3
	}
	raw, ok := d["written_at"]
	var w int64
	if ok {
		s := strings.TrimSpace(string(raw))
		switch {
		case s == "true":
			w = 1
		case s == "false":
			w = 0
		case strings.HasPrefix(s, `"`):
			var str string
			if json.Unmarshal(raw, &str) != nil {
				return 3
			}
			n, err := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
			if err != nil {
				return 3
			}
			w = n
		default:
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return 3
			}
			w = int64(f)
		}
	}
	if w >= since {
		return 0
	}
	return 1
}

// waitHeartbeat is kit_update.sh::wait_heartbeat: fresh, absent or unread, polled every ten seconds.
func (r *runner) waitHeartbeat(since int64) string {
	project := r.k.project()
	if project == "" {
		return "absent"
	}
	limit := r.hbWait()
	waited := time.Duration(0)
	rc, unread := 1, false
	for {
		rc = heartbeatFresh(project, since)
		if rc == 0 {
			return "fresh"
		}
		if rc == 3 {
			unread = true
		}
		if waited >= limit {
			break
		}
		r.waitFn(10 * time.Second)
		waited += 10 * time.Second
	}
	if rc == 3 && unread {
		return "unread"
	}
	return "absent"
}

// stopSlots stops every identity of the kit through its slot library, as kit_update.sh does.
func (r *runner) stopSlots() {
	if !have("docker") {
		return
	}
	script := `KIT="$1"
{ [ -r "$KIT/slots.sh" ] && . "$KIT/slots.sh" && declare -F slot_compose >/dev/null 2>&1; } && KSLOTS="$(slot_ids --all)" || exit 9
for k in $KSLOTS; do slot_compose "$k" stop 2>&1 | head -5; done
echo "[updater] the miner's containers are stopped, every identity of this kit (slots: $(echo $KSLOTS)): $(slot_run_hint 0 stop)."`
	res := runCmd(r.k.Repo, nil, 30*time.Minute, "bash", "-c", script, "bash", r.k.Dir)
	if res.Code == 9 {
		r.say(fmt.Sprintf("[updater] the miner's containers were left running: the slot library (%s/slots.sh) or this kit's slots could not be read. Stop each identity with bash %s/slots.sh run <k> stop.", r.k.Dir, r.k.Dir))
		return
	}
	for _, l := range strings.Split(strings.TrimRight(res.both(), "\n"), "\n") {
		if l != "" {
			r.say(l)
		}
	}
}

// runCmdStream runs a command whose output goes to the terminal (when there is one) and to the log.
func runCmdStream(dir string, stdout io.Writer, logPath string, name string, args ...string) int {
	var sinks []io.Writer
	if stdout != nil {
		sinks = append(sinks, stdout)
	}
	var lf *os.File
	if logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644); err == nil {
			lf = f
			sinks = append(sinks, f)
		}
	}
	w := io.MultiWriter(sinks...)
	if len(sinks) == 0 {
		w = io.Discard
	}
	c := newCmd(dir, name, args...)
	c.Stdout, c.Stderr = w, w
	err := afterWait(c, c.Run())
	if lf != nil {
		lf.Close()
	}
	return exitCodeOf(err)
}

// appendLog adds one line to a log that keeps its newer half past logMaxBytes.
func appendLog(path, line string) {
	if fi, err := os.Stat(path); err == nil && fi.Size() > logMaxBytes {
		if b, err := os.ReadFile(path); err == nil {
			half := b[len(b)/2:]
			if i := strings.IndexByte(string(half), '\n'); i >= 0 {
				half = half[i+1:]
			}
			writeAtomic(path, half, 0o644)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintln(f, line)
	f.Close()
}
