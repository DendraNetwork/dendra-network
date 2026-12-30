package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// At the halt the SDK writes Plan (an integer height) into the node volume.
// AutoCLI can print that same int64 as a decimal string.
type localPlan struct {
	Name   string
	Height int64
}

func readHeight(raw json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v < 0 {
		return 0, errors.New("invalid upgrade height")
	}
	return v, nil
}
func parseLocalPlan(b []byte) (localPlan, error) {
	var d struct {
		Name   string
		Height json.RawMessage
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return localPlan{}, err
	}
	h, err := readHeight(d.Height)
	if err != nil || h == 0 || !governedName.MatchString(d.Name) {
		return localPlan{}, errors.New("invalid local upgrade name or height")
	}
	return localPlan{d.Name, h}, nil
}

type watchedUpgrade struct {
	Plan              localPlan
	Tag, Image, Phase string
}

var minerGoDigest = regexp.MustCompile(`^ghcr\.io/dendranetwork/dendra-miner-go@sha256:[0-9a-f]{64}$`)

func (k *installedMiner) recordUpgrade(rec watchedUpgrade) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(k.dir, "node-upgrade.json"), append(b, '\n'), 0600)
}

func (k *installedMiner) queryUpgrade(args ...string) result {
	cmd := []string{"exec", k.nodeID, "dendrad", "query", "upgrade"}
	cmd = append(cmd, args...)
	return k.docker(append(cmd, "--node", "tcp://127.0.0.1:26657", "--output", "json")...)
}

func (k *installedMiner) scheduled() (localPlan, error) {
	r := k.queryUpgrade("plan")
	if !r.ok() {
		return localPlan{}, checked(r)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(r.Out, &doc); err != nil || doc == nil {
		return localPlan{}, errors.New("unreadable local upgrade plan response")
	}
	if len(doc) == 0 || len(doc) == 1 && string(doc["plan"]) == "null" {
		return localPlan{}, nil
	}
	if len(doc) != 1 {
		return localPlan{}, errors.New("unexpected local plan response")
	}
	plan, err := parseLocalPlan(doc["plan"])
	return plan, err
}

func (k *installedMiner) nodeFile(id, path string) ([]byte, error) {
	r := k.docker("cp", id+":"+path, "-")
	if !r.ok() {
		if strings.Contains(string(r.Err), "Could not find the file "+path+" in container") {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("read %s: %s", path, r.both())
	}
	ar := tar.NewReader(bytes.NewReader(r.Out))
	h, err := ar.Next()
	if err != nil || h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != filepath.Base(path) || h.Size > 1<<20 {
		return nil, fmt.Errorf("invalid Docker archive for %s", path)
	}
	return io.ReadAll(ar)
}

func readUpgrade(path string) (watchedUpgrade, error) {
	var rec watchedUpgrade
	b, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(b, &rec) != nil || !governedName.MatchString(rec.Plan.Name) || rec.Plan.Height <= 0 {
			return rec, errors.New("unreadable node upgrade record")
		}
		switch rec.Phase {
		case "voted":
			if rec.Tag != "" || rec.Image != "" {
				return rec, errors.New("unexpected image in a vote record")
			}
		case "staged", "applying", "applied":
			if !releaseTagRE.MatchString(rec.Tag) || !minerGoDigest.MatchString(rec.Image) {
				return rec, errors.New("unreadable node release record")
			}
		default:
			return rec, errors.New("unknown node upgrade phase")
		}
	} else if !os.IsNotExist(err) {
		return rec, err
	}
	return rec, nil
}

func (k *installedMiner) confirmApplied(rec watchedUpgrade) error {
	r := k.queryUpgrade("applied", rec.Plan.Name)
	if err := checked(r); err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(r.Out, &doc); err != nil {
		return err
	}
	h, err := readHeight(doc["height"])
	if len(doc) != 1 || err != nil || h != rec.Plan.Height {
		return fmt.Errorf("waiting for %s to be applied locally at block %d", rec.Plan.Name, rec.Plan.Height)
	}
	return nil
}

// An applying transaction belongs to the watcher until local application is confirmed.
func (k *installedMiner) replayPin() error {
	rec, err := k.confirmedPin()
	if err != nil {
		return err
	}
	if rec.Phase != "applied" {
		fmt.Println("staged")
		return nil
	}
	fmt.Println(governedName.FindStringSubmatch(rec.Plan.Name)[1], rec.Image)
	return nil
}

func (k *installedMiner) confirmedPin() (watchedUpgrade, error) {
	rec, err := k.appliedPin()
	if err != nil || rec.Phase != "applied" {
		return rec, err
	}
	pin, err := k.resolve(k.repo, k.env.values["DENDRA_RELEASE_SIGNERS_SHA256"], rec.Plan.Name, rec.Tag)
	if err != nil {
		return rec, err
	}
	if pin == nil || pin.Reference != rec.Image || pin.Tag != rec.Tag {
		return rec, errors.New("the recorded node release is no longer verified")
	}
	return rec, nil
}

func (k *installedMiner) appliedPin() (watchedUpgrade, error) {
	rec, err := readUpgrade(filepath.Join(k.dir, "node-upgrade.json"))
	if err != nil {
		return rec, err
	}
	if rec.Phase == "applying" {
		return rec, errors.New("the node is applying its voted upgrade")
	}
	if rec.Phase != "applied" {
		prior, err := readUpgrade(filepath.Join(k.dir, "node-pin.json"))
		if err != nil {
			return rec, err
		}
		if prior.Phase == "" && (rec.Phase == "staged" || rec.Phase == "voted") && k.env.values["DENDRA_NODE_GO_IMAGE"] == "" {
			return rec, nil
		}
		rec = prior
	}
	if rec.Phase != "applied" || rec.Image != k.env.values["DENDRA_NODE_GO_IMAGE"] {
		return rec, errors.New("the installed pin has no matching applied record")
	}
	id, c, err := k.service("node", true)
	if err != nil {
		return rec, err
	}
	if id == "" || c.Config.Image != rec.Image {
		return rec, errors.New("the running node differs from the confirmed upgrade")
	}
	k.nodeID = id
	return rec, k.confirmApplied(rec)
}

func (k *installedMiner) releaseEpoch() error {
	epoch, err := strconv.ParseUint(k.env.values["NODE_EPOCH"], 10, 32)
	if err != nil || epoch == 0 {
		return errors.New("unreadable installed node epoch")
	}
	if k.env.values["DENDRA_NODE_GO_IMAGE"] == "" {
		rec, err := readUpgrade(filepath.Join(k.dir, "node-upgrade.json"))
		if err != nil {
			return err
		}
		if rec.Phase == "applying" {
			return errors.New("the node is applying its voted upgrade")
		}
		if rec.Phase == "applied" {
			applied, err := strconv.ParseUint(governedName.FindStringSubmatch(rec.Plan.Name)[1], 10, 32)
			if err != nil || applied != epoch {
				return errors.New("the installed epoch does not match the recorded upgrade")
			}
		}
		fmt.Println(epoch)
		return nil
	}
	rec, err := k.appliedPin()
	if err != nil {
		return err
	}
	next, err := strconv.ParseUint(governedName.FindStringSubmatch(rec.Plan.Name)[1], 10, 32)
	if err != nil || next <= epoch {
		return errors.New("the applied epoch does not advance the installed release")
	}
	builtFor, err := k.nodeFile(k.nodeID, "/app/built-for/CONSENSUS_EPOCH")
	line, _, _ := strings.Cut(string(builtFor), "\n")
	if err != nil || line != strconv.FormatUint(next, 10) {
		return errors.New("the running image does not declare the applied epoch")
	}
	fmt.Println(next, rec.Tag, rec.Image)
	return nil
}

func (k *installedMiner) watch() error {
	if k.env.values["DENDRA_NODE_MODE"] != "on" {
		return errors.New("unreadable local node mode")
	}
	id, c, err := k.service("node", false)
	if err != nil {
		return err
	}
	rec, err := readUpgrade(filepath.Join(k.dir, "node-upgrade.json"))
	if err != nil {
		return err
	}
	if id == "" {
		if rec.Phase != "applying" {
			return errors.New("the installed node is missing")
		}
		return k.resumeMissing(rec)
	}
	k.nodeID = id
	if rec.Phase == "applying" && c.Config.Image == rec.Image {
		if c.State.Status == "created" {
			if err := k.verifyHalt(rec); err != nil {
				return err
			}
			return checked(k.docker("start", id))
		}
		return k.finishNodeUpgrade(rec)
	}
	var plan localPlan
	online := c.State.Running && c.State.Status == "running"
	if !online && c.State.Status != "restarting" && c.State.Status != "exited" {
		return errors.New("unreadable local node state")
	}
	if online {
		plan, err = k.scheduled()
		if err != nil {
			return err
		}
	}
	if online && plan.Name == "" {
		if rec.Phase == "staged" || rec.Phase == "voted" {
			return os.Remove(filepath.Join(k.dir, "node-upgrade.json"))
		}
		if rec.Phase == "applying" {
			return errors.New("the pending upgrade no longer matches the local chain")
		}
		return nil
	}
	epoch, halt, err := k.nodeEpochAndHalt(id)
	if err != nil {
		return err
	}
	if !online {
		if (rec.Phase != "staged" && rec.Phase != "applying" && rec.Phase != "voted") || halt != rec.Plan {
			return errors.New("the stopped node has no halt matching the locally voted plan")
		}
		plan = rec.Plan
	}
	n, err := strconv.ParseInt(governedName.FindStringSubmatch(plan.Name)[1], 10, 64)
	if err != nil || n-1 != epoch {
		return fmt.Errorf("%s is not the successor of node epoch %d", plan.Name, epoch)
	}
	if halt.Name != "" && halt != plan {
		return fmt.Errorf("local plan and SDK halt record disagree: %v, %v", plan, halt)
	}
	if halt.Name == "" && rec.Plan == plan && rec.Phase == "staged" {
		return nil
	}
	if online && halt.Name == "" && rec.Plan != plan {
		// A signed image can appear after the node halts. Keep the vote independently of release availability.
		if err := k.recordUpgrade(watchedUpgrade{Plan: plan, Phase: "voted"}); err != nil {
			return err
		}
	}
	return k.pullNodeUpgrade(plan, rec, halt.Name != "")
}

func (k *installedMiner) finishNodeUpgrade(rec watchedUpgrade) error {
	if err := k.confirmApplied(rec); err != nil {
		return err
	}
	rec.Phase = "applied"
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(k.dir, "node-pin.json"), b, 0600); err != nil {
		return err
	}
	if err := k.recordUpgrade(rec); err != nil {
		return err
	}
	fmt.Printf("The local node applied release %s at block %d.\n", rec.Tag, rec.Plan.Height)
	return nil
}

func (k *installedMiner) nodeEpochAndHalt(id string) (int64, localPlan, error) {
	current, err := k.nodeFile(id, "/app/built-for/CONSENSUS_EPOCH")
	if err != nil {
		return 0, localPlan{}, err
	}
	line, _, _ := strings.Cut(string(current), "\n")
	epoch, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if err != nil || epoch <= 0 {
		return 0, localPlan{}, errors.New("unreadable node image epoch")
	}
	raw, err := k.nodeFile(id, "/data/state/data/upgrade-info.json")
	var halt localPlan
	if err == nil {
		halt, err = parseLocalPlan(raw)
		if err != nil {
			return 0, localPlan{}, err
		}
		n, err := strconv.ParseInt(governedName.FindStringSubmatch(halt.Name)[1], 10, 64)
		if err != nil {
			return 0, localPlan{}, err
		}
		// The SDK keeps the preceding halt record.
		if n <= epoch {
			halt = localPlan{}
		}
	} else if !os.IsNotExist(err) {
		return 0, localPlan{}, err
	}
	return epoch, halt, nil
}

func (k *installedMiner) pullNodeUpgrade(plan localPlan, rec watchedUpgrade, halted bool) error {
	tag := ""
	if rec.Plan == plan && rec.Phase == "applying" {
		tag = rec.Tag
	}
	pin, err := k.resolve(k.repo, k.env.values["DENDRA_RELEASE_SIGNERS_SHA256"], plan.Name, tag)
	if err != nil {
		return err
	}
	if pin == nil || !releaseTagRE.MatchString(pin.Tag) || !minerGoDigest.MatchString(pin.Reference) {
		return errors.New("invalid verified miner image digest")
	}
	if tag != "" && (pin.Tag != rec.Tag || pin.Reference != rec.Image) {
		return errors.New("the verified release differs from the staged image")
	}
	if err := checked(k.docker("pull", pin.Reference)); err != nil {
		return err
	}
	rec = watchedUpgrade{Plan: plan, Tag: pin.Tag, Image: pin.Reference, Phase: "staged"}
	if !halted {
		return k.recordUpgrade(rec)
	}
	if err := k.confirmHalt(rec); err != nil {
		return err
	}
	return k.startNodeImage(rec)
}

func (k *installedMiner) startNodeImage(rec watchedUpgrade) error {
	if err := k.checkComposeImage("node", rec.Image); err != nil {
		return err
	}
	rec.Phase = "applying"
	if err := k.recordUpgrade(rec); err != nil {
		return err
	}
	k.env.set("DENDRA_NODE_GO_IMAGE", rec.Image)
	if err := k.env.save(); err != nil {
		return err
	}
	return checked(k.compose("up", "-d", "--no-deps", "--no-build", "node"))
}

// Compose can be interrupted between removing the old container and creating
// its successor. Recover only from the same existing volume and signed release.
func (k *installedMiner) resumeMissing(rec watchedUpgrade) error {
	if err := k.verifyHalt(rec); err != nil {
		return err
	}
	return k.startNodeImage(rec)
}

func (k *installedMiner) verifyHalt(rec watchedUpgrade) error {
	pin, err := k.resolve(k.repo, k.env.values["DENDRA_RELEASE_SIGNERS_SHA256"], rec.Plan.Name, rec.Tag)
	if err != nil {
		return err
	}
	if pin == nil || pin.Reference != rec.Image || pin.Tag != rec.Tag {
		return errors.New("pending node image no longer matches the verified release")
	}
	return k.confirmHalt(rec)
}

func (k *installedMiner) confirmHalt(rec watchedUpgrade) error {
	volume := k.nodeVolume()
	if err := checked(k.docker("volume", "inspect", volume)); err != nil {
		return err
	}
	r := k.docker("run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--mount", "type=volume,source="+volume+",target=/data/state,readonly", rec.Image, "node-halt-record")
	if err := checked(r); err != nil {
		return err
	}
	halt, err := parseLocalPlan(r.Out)
	if err != nil || halt != rec.Plan {
		return errors.New("the existing node volume does not confirm the pending halt")
	}
	return nil
}
