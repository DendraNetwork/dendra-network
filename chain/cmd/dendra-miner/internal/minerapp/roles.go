//go:build linux

package minerapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const judgeRequestName = "judge-request.json"
const judgeResultName = "judge-result"

type judgeRequest struct {
	CID, Name, Role string
}

func (t target) gpuInstalled() bool {
	return t.Env["DENDRA_GPU"] == "on" && cardRE.MatchString(t.Env["DENDRA_GPU_UUID"])
}

func (i *installation) judgeScript() string {
	clone, err := readSmall(filepath.Join(i.root, "app", "kit-clone"))
	if err != nil || !filepath.IsAbs(clone) {
		return ""
	}
	script := filepath.Join(clone, "deploy", "mainnet-miner", "control.sh")
	if info, err := os.Lstat(script); err == nil && info.Mode().IsRegular() {
		return script
	}
	return ""
}

func (i *installation) queueJudge(ctx context.Context, slot int, id, name, role string) (string, error) {
	if slot != 0 {
		return "", errors.New("the judge is managed from slot 0")
	}
	s := &i.actions[0]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil || i.judgePending() {
		return "", errors.New("an action is already running")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t, err := i.target(ctx, slot)
	if err != nil || t.CID != id || t.Name != name || t.State != "running" {
		return "", errors.New("start the verified miner in slot 0 before changing the judge")
	}
	if i.judgeScript() == "" {
		return "", errors.New("the installed kit control could not be found")
	}
	request, err := json.Marshal(judgeRequest{CID: id, Name: name, Role: role})
	if err != nil {
		return "", err
	}
	if err := os.Remove(filepath.Join(i.root, "app", judgeResultName)); err != nil && !os.IsNotExist(err) {
		return "", errors.New("the previous judge switch result could not be cleared")
	}
	if err := atomicFile(filepath.Join(i.root, "app", judgeRequestName), request, 0600); err != nil {
		return "", errors.New("the kit could not queue the judge switch")
	}
	return "Judge switch queued. Reload this page to check the result.", nil
}

func (i *installation) judgePending() bool {
	_, err := os.Lstat(filepath.Join(i.root, "app", judgeRequestName))
	return !os.IsNotExist(err)
}

func (i *installation) judgeResult() string {
	if i.judgePending() {
		return "The judge switch is queued or running. Reload this page to check the result."
	}
	message, _ := readSmall(filepath.Join(i.root, "app", judgeResultName))
	return message
}

// RunJudge consumes the request from a separate systemd unit or cron job.
func RunJudge(root string) (err error) {
	i := installation{root: root, run: docker}
	if !i.judgePending() {
		return nil
	}
	app := filepath.Join(root, "app")
	worker, err := lock(app, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer worker.Close()
	if !i.judgePending() {
		return nil
	}
	path := filepath.Join(app, judgeRequestName)
	defer func() { err = errors.Join(err, os.Remove(path)) }()
	message := "The queued judge switch could not be read."
	var req judgeRequest
	if raw, err := readSmall(path); err == nil && json.Unmarshal([]byte(raw), &req) == nil &&
		cidRE.MatchString(req.CID) && (req.Role == "on" || req.Role == "off") {
		message = i.runJudge(req)
	}
	return atomicFile(filepath.Join(app, judgeResultName), []byte(message+"\n"), 0600)
}

func (i *installation) runJudge(req judgeRequest) string {
	readTarget := func() (target, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return i.target(ctx, 0)
	}
	t, err := readTarget()
	if err != nil || t.CID != req.CID || t.Name != req.Name || t.State != "running" {
		return "The verified miner changed before the judge switch could start."
	}
	script := i.judgeScript()
	if script == "" {
		return "The installed kit control could not be found."
	}
	var output judgeOutput
	cmd := exec.Command("/bin/bash", script, "--dir", filepath.Dir(i.root), "judge", req.Role)
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return "The kit could not start the judge switch."
		}
		if !output.long {
			output.keep(string(output.line))
		}
		if len(output.lines) != 0 {
			return strings.Join(output.lines, " ")
		}
		return fmt.Sprintf("The judge switch failed with exit status %d. Run the judge control from the rig terminal for details.", exit.ExitCode())
	}
	t, err = readTarget()
	if err == nil && t.Name == req.Name && t.Conf["judge"] == req.Role {
		return "The kit turned the judge " + req.Role + "."
	}
	return "The kit did not confirm the judge switch. Run the judge control from the rig terminal for details."
}

// Keep only known messages. Docker and the installer can print credentials or paths.
type judgeOutput struct {
	line  []byte
	long  bool
	lines []string
}

func (o *judgeOutput) Write(p []byte) (int, error) {
	size := len(p)
	for len(p) > 0 {
		part, rest, complete := bytes.Cut(p, []byte("\n"))
		o.long = o.long || len(o.line)+len(part) > 160
		if !o.long {
			o.line = append(o.line, part...)
		}
		if complete {
			if !o.long {
				o.keep(string(o.line))
			}
			o.line, o.long = o.line[:0], false
		}
		p = rest
	}
	return size, nil
}

func (o *judgeOutput) keep(line string) {
	switch line {
	case "the judge engine could not start", "the judge model download failed", "the judge model verification failed",
		"the judge memory check failed", "the memory survey found no measured room for a judge",
		"the judge could not confirm withdrawal from the jury", "the kit could not apply the judge setting",
		"the judge is the only role on this machine", "a kit update needs to finish first",
		"the pending judge switch belongs to a different installation", "unreadable pending judge switch",
		"The installed release verifier failed its checksum.":
	default:
		switch {
		case strings.HasPrefix(line, "the judge needs "):
			line = "there is too little disk space for the judge"
		case strings.HasPrefix(line, "kit update lock: "), strings.HasPrefix(line, "installation lock: "):
			line = "the installer or updater is busy"
		default:
			return
		}
	}
	if len(o.lines) == 3 {
		o.lines = o.lines[1:]
	}
	o.lines = append(o.lines, sentence(errors.New(line)))
}
