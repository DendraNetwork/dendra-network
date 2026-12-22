//go:build linux

// Package minerapp serves the operator's installed mainnet miner from the host.
package minerapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const minerBin = "/usr/local/bin/dendra-miner"

var cidRE = regexp.MustCompile("^[0-9a-f]{64}$")
var nameRE = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,100}$")
var cardRE = regexp.MustCompile("^GPU-[a-f0-9-]+$")
var errUnavailable = errors.New("the selected container could not be verified. Check Docker and the installed settings")

// sentence is the text the page and the action reply show for an error: a Go error string starts in lower case and
// has no closing period, and the operator reads a sentence.
func sentence(err error) string {
	text := err.Error()
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 || first == utf8.RuneError {
		return text
	}
	text = string(unicode.ToUpper(first)) + text[size:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}

type command func(context.Context, ...string) ([]byte, error)
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errors.New("output limit exceeded")
	}
	return b.buf.Write(p)
}
func docker(ctx context.Context, args ...string) ([]byte, error) {
	limit := 25 * time.Second
	switch wait := ctx.Value(longRun{}).(type) {
	case time.Duration:
		limit = wait
	case bool:
		// A signed message waits for its block, so its reply comes later than a reading: it waits for longer than the
		// verb's own budget, so the verb always answers first.
		limit = stakeDockerLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	c := exec.CommandContext(ctx, "docker", args...)
	out := &boundedBuffer{limit: 2 << 20}
	c.Stdout = out
	if args[0] == "logs" {
		c.Stderr = out
	}
	c.WaitDelay = time.Second
	err := c.Run()
	return out.buf.Bytes(), err
}
func readSmall(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return "", errUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 65537))
	if len(b) > 65536 {
		return "", errUnavailable
	}
	return strings.TrimSpace(string(b)), err
}
func settings(path string) map[string]string {
	raw, err := readSmall(path)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for line := range strings.SplitSeq(raw, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if ok && !strings.HasPrefix(k, "#") {
			if _, dup := out[k]; dup {
				return nil
			}
			out[k] = v
		}
	}
	return out
}

type installation struct {
	history   history
	processes [64]process
	monitor   monitor

	root    string
	run     command
	actions [64]slotAction
}
type target struct {
	Slot                                               int
	Name, Project, Dir, CID, State, Container, Started string
	Env, Conf                                          map[string]string
}

func (i *installation) cards() ([]string, error) {
	env := settings(filepath.Join(i.root, ".env"))
	if env["DENDRA_NETWORK"] != "mainnet" {
		return nil, errUnavailable
	}
	raw := env["DENDRA_SLOT_CARDS"]
	if raw == "" {
		return []string{""}, nil
	}
	list := strings.Split(raw, ",")
	seen := map[string]bool{}
	for _, card := range list {
		if len(list) > 64 || !cardRE.MatchString(card) || seen[card] {
			return nil, errUnavailable
		}
		seen[card] = true
	}
	return list, nil
}
func (i *installation) target(ctx context.Context, slot int) (target, error) {
	return i.checkedTarget(ctx, slot, nil)
}
func (i *installation) checkedTarget(ctx context.Context, slot int, batch inventory) (target, error) {
	t := target{Slot: slot, Dir: i.root, Project: "dendra-miner-mainnet"}
	cards, err := i.cards()
	if err != nil || slot < 0 || slot >= len(cards) {
		return t, errUnavailable
	}
	if slot > 0 {
		n := strconv.Itoa(slot)
		t.Dir = filepath.Join(i.root, "gpu", n)
		t.Project += "-g" + n
	}
	envPath := filepath.Join(t.Dir, ".env")
	if _, err := os.Lstat(envPath); slot > 0 && os.IsNotExist(err) {
		return t, fmt.Errorf("slot %d is waiting for its settings", slot)
	}
	real, err := filepath.EvalSymlinks(t.Dir)
	if err != nil || real != t.Dir {
		return t, errUnavailable
	}
	path := filepath.Join(t.Dir, "dendra-miner.conf")
	t.Env = settings(envPath)
	t.Conf = settings(path)
	t.Name = t.Env["DENDRA_MINER_ID"]
	if t.Conf["network"] != "mainnet" || t.Env["DENDRA_NETWORK"] != "mainnet" || !nameRE.MatchString(t.Name) || t.Env["DENDRA_GPU_UUID"] != cards[slot] {
		return t, errUnavailable
	}
	if marker := filepath.Join(t.Dir, ".card-slot-paused"); cards[slot] != "" {
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			card, err := readSmall(marker)
			if err != nil || card != cards[slot] {
				return t, errUnavailable
			}
			return t, fmt.Errorf("card %s is paused until the kit can use it again", card)
		}
	}
	var id string
	var pieces []string
	if batch != nil {
		row, ok := batch[t.Project]
		if !ok {
			return t, errUnavailable
		}
		id, pieces, t.Container, t.Started = row.id, row.parts, row.name, row.started
	} else {
		id, err = i.service(ctx, t.Project, "miner")
		if err != nil {
			return t, err
		}
		raw, err := i.run(ctx, "inspect", "--format", inspectFields, id)
		if err != nil {
			return t, errUnavailable
		}
		pieces = strings.Split(strings.TrimSpace(string(raw)), "|")
	}
	var mounts []struct{ Source, Destination string }
	var argv []string
	if len(pieces) != 3 || json.Unmarshal([]byte(pieces[0]), &mounts) != nil || json.Unmarshal([]byte(pieces[1]), &argv) != nil || len(argv) != 3 || argv[0] != "run" || argv[1] != "--id" || argv[2] != t.Name {
		return t, errUnavailable
	}
	switch pieces[2] {
	case "created", "running", "paused", "restarting", "exited", "dead":
	default:
		return t, errUnavailable
	}
	for _, m := range mounts {
		if m.Source == path && m.Destination == "/data/config/dendra-miner.conf" {
			t.CID = id
			t.State = pieces[2]
			return t, nil
		}
	}
	return t, errUnavailable
}
func (i *installation) service(ctx context.Context, project, service string) (string, error) {
	raw, err := i.run(ctx, "ps", "-aq", "--no-trunc", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service="+service, "--filter", "label=com.docker.compose.oneoff=False")
	id := strings.TrimSpace(string(raw))
	if err == nil && id == "" {
		return "", errors.New("no container is installed for this service")
	}
	if err != nil || !cidRE.MatchString(id) {
		return "", errUnavailable
	}
	return id, nil
}
func lock(path string, how int) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err = syscall.Flock(fd, how|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("the installer or updater is busy")
	}
	return f, nil
}

// A stop cancels the preceding start and waits for it to leave the installer locks.
// Restart is stop followed by start, so cancellation cannot leave a queued Docker restart.
type slotAction struct {
	mu       sync.Mutex
	done     chan struct{}
	cancel   context.CancelFunc
	stopping bool
	// sending is true while a stake message of this slot is in flight; unresolved is true from a send that ended
	// without a proof until the Stake page has read the stake again.
	sending, unresolved bool
}

func stopAction(verb string) bool { return verb == "stop" || verb == "gpu-off" }

// actAmount runs one action of a slot; amount is udndr, digits, for the Stake page's actions and empty otherwise.
func (i *installation) actAmount(ctx context.Context, slot int, id, name, verb, amount string) (string, error) {
	if slot < 0 || slot >= 64 || !cidRE.MatchString(id) {
		return "", errUnavailable
	}
	if amount != "" && !isStakeVerb(verb) {
		return "", errUnavailable
	}
	switch verb {
	case "judge-on", "judge-off":
		return i.queueJudge(ctx, slot, id, name, strings.TrimPrefix(verb, "judge-"))
	case "start", "stop", "restart", "gpu-on", "gpu-off", "health-check", "machine-test", "reachability-test":
	default:
		if !isStakeVerb(verb) {
			return "", errUnavailable
		}
	}
	s := &i.actions[slot]
	s.mu.Lock()
	stopping := stopAction(verb)
	send := isStakeSend(verb)
	if s.stopping || (s.done != nil && !stopping) || (slot == 0 && i.judgePending()) {
		s.mu.Unlock()
		return "", errors.New("an action is already running")
	}
	if stopping && s.sending {
		s.mu.Unlock()
		return "", errors.New("a stake change is being sent: wait for its answer before you stop the miner")
	}
	if send && s.unresolved {
		s.mu.Unlock()
		return "", errStakeUnresolved
	}
	previous := s.done
	if previous != nil {
		s.cancel()
	}
	limit := 50 * time.Second
	if send {
		limit = stakeActionLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	done := make(chan struct{})
	s.done, s.cancel, s.stopping, s.sending = done, cancel, stopping, send
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		close(done)
		if s.done == done {
			s.done = nil
			s.stopping = false
			s.sending = false
		}
		s.mu.Unlock()
	}()
	if previous != nil {
		select {
		case <-previous:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	u, err := lock(filepath.Join(i.root, ".kit-update.lock"), syscall.LOCK_SH)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if u != nil {
		defer u.Close()
	}
	f, err := lock(i.root, syscall.LOCK_EX)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if slot > 0 {
		sf, err := lock(filepath.Join(i.root, "gpu", strconv.Itoa(slot)), syscall.LOCK_EX)
		if err != nil {
			return "", err
		}
		defer sf.Close()
	}
	t, err := i.target(ctx, slot)
	if err != nil || t.CID != id || t.Name != name {
		return "", errUnavailable
	}
	if isStakeVerb(verb) {
		if t.CID == "" || t.State != "running" {
			return "", errors.New("start the miner before you change its stake")
		}
		out, err := i.stakeAct(ctx, t, verb, amount)
		var unknown outcomeUnknown
		if errors.As(err, &unknown) {
			s.mu.Lock()
			s.unresolved = true
			s.mu.Unlock()
		}
		return out, err
	}
	switch verb {
	case "health-check", "machine-test":
		return i.selfTest(ctx, t, verb)
	case "reachability-test":
		return i.reachability(ctx, t)
	case "gpu-on", "gpu-off":
		if !t.gpuInstalled() {
			return "", errors.New("this slot has no verified graphics card setting")
		}
		if t.Conf["judge"] != "off" {
			return "", errors.New("turn the judge off before changing GPU mining on this slot")
		}
		verb = map[string]string{"gpu-on": "start", "gpu-off": "stop"}[verb]
		if verb == "start" && t.State == "running" {
			return "", i.keepStopped(slot, false)
		}
		if verb == "stop" && t.State == "exited" {
			return "", i.keepStopped(slot, true)
		}
	}
	if verb == "restart" {
		if _, err = i.run(ctx, "stop", id); err != nil {
			return "", errors.New("docker could not stop the miner")
		}
		verb = "start"
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	var kept error
	if verb == "stop" {
		kept = i.keepStopped(slot, true)
	}
	if _, err = i.run(ctx, verb, id); err != nil {
		return "", fmt.Errorf("docker could not %s the miner", verb)
	}
	t, err = i.target(ctx, slot)
	if err != nil || t.CID != id || ((verb == "stop") != (t.State == "exited")) || (verb == "start" && t.State != "running") {
		return "", errors.New("docker has not confirmed the requested state")
	}
	if verb == "start" {
		kept = i.keepStopped(slot, false)
	}
	return "", kept
}

// keepStopped writes or removes the owner's stop request for a slot. The kit's recovery after a Docker restart
// (network-boot.sh) leaves a slot that has one alone, like after control.sh stop.
func (i *installation) keepStopped(slot int, stopped bool) error {
	mark := filepath.Join(i.root, "app", "stopped-"+strconv.Itoa(slot))
	if stopped {
		if err := atomicFile(mark, nil, 0600); err != nil {
			return errors.New("the miner is stopped, but the app folder cannot be written: a Docker restart may start it again")
		}
		return nil
	}
	if err := os.Remove(mark); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("the miner is running, but its old stop request cannot be removed: check the app folder's permissions")
	}
	return nil
}
func decode(raw []byte) map[string]any {
	var v map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil || d.Decode(new(any)) != io.EOF {
		return nil
	}
	return v
}
