package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Preserve whether the installer chose the role automatically (no --judge)
// until the operator explicitly switches it. The next update replays that choice.
func judgeArgs(args, role string) (string, error) {
	words := strings.Fields(args)
	if len(words) == 0 {
		return "", errors.New("the miner has no recorded installation options")
	}
	var kept []string
	found := false
	for i := 0; i < len(words); i++ {
		if words[i] != "--judge" {
			kept = append(kept, words[i])
			continue
		}
		i++
		if found || i >= len(words) || (words[i] != "on" && words[i] != "off" && words[i] != "auto") {
			return "", errors.New("invalid recorded judge option")
		}
		found = true
	}
	return strings.Join(append(kept, "--judge", role), " "), nil
}

type judgeChange struct {
	Role, Args, Profiles string
	EngineRunning        bool
}

func (k *installedMiner) recreateMiner() error {
	return checked(k.compose("up", "-d", "--no-deps", "--no-build", "--force-recreate", "miner"))
}

// The host sees Docker's data disk and the CPU engine's share of available memory.
func (k *installedMiner) judgeResources() error {
	disk := k.docker("info", "--format", "{{.DockerRootDir}}")
	if err := checked(disk); err != nil {
		return err
	}
	path := disk.text()
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(string(kernel)), "microsoft") {
		path = "/mnt/c"
	}
	if !filepath.IsAbs(path) {
		return errors.New("unreadable Docker data directory")
	}
	free := runCmd(k.repo, nil, time.Minute, "df", "-BG", "--output=avail", path)
	if err := checked(free); err != nil {
		return err
	}
	fields := strings.Fields(free.text())
	if len(fields) == 0 {
		return errors.New("unreadable free disk")
	}
	gb, err := strconv.ParseUint(strings.TrimSuffix(fields[len(fields)-1], "G"), 10, 64)
	floor := uint64(32)
	if raw := k.env.values["DENDRA_MIN_DISK_GB_JUDGE"]; raw != "" {
		var floorErr error
		floor, floorErr = strconv.ParseUint(raw, 10, 63)
		if floorErr != nil {
			return errors.New("unreadable judge disk floor")
		}
	}
	if err != nil || gb < floor {
		return fmt.Errorf("the judge needs %d GiB free on %s", floor, path)
	}
	r := runCmd(k.repo, nil, 3*time.Minute, "env", "DENDRA_SURVEY_MINER_KIT="+k.kitDir, "DENDRA_SURVEY_REPO="+k.repo, "bash", filepath.Join(k.repo, "deploy", "hw_probe.sh"), "--judge-survey", "--json")
	if err := checked(r); err != nil {
		return err
	}
	var survey struct {
		Mode  string `json:"judge_mode"`
		Room  *int64 `json:"room_quiet_mb"`
		Model *int64 `json:"judge_footprint_mb"`
	}
	if json.Unmarshal(r.Out, &survey) != nil || survey.Room == nil || survey.Model == nil || *survey.Model <= 0 || *survey.Room < *survey.Model || (survey.Mode != "resident" && survey.Mode != "on-demand") {
		return errors.New("the memory survey found no measured room for a judge")
	}
	return nil
}

// A failed recreation may have already seated the candidate. Keep or recover
// its worker until the same withdrawal gate used by an ordinary switch opens.
func (k *installedMiner) withdrawRunning(image string) error {
	id, c, err := k.service("miner", true)
	if err != nil {
		return err
	}
	if id == "" {
		if err := checked(k.compose("--profile", "judge", "up", "-d", "--no-deps", "ollama-cpu")); err != nil {
			return err
		}
		if err := k.recreateMiner(); err != nil {
			return err
		}
		id, c, err = k.service("miner", true)
		if err != nil {
			return err
		}
	}
	if id == "" || c.Config.Image != image {
		return errors.New("the running judge differs from the installed miner")
	}
	return checked(k.docker("exec", id, "dendra-miner", "judge-check", "withdraw"))
}

func (k *installedMiner) switchJudge(role string) error {
	conf := &k.config
	marker := filepath.Join(k.dir, ".judge-switch.pending")
	image := k.env.values["DENDRA_MINER_GO_IMAGE"]
	restore := func(old judgeChange) error {
		if old.Role != "on" && conf.values["judge"] == "on" {
			if err := k.withdrawRunning(image); err != nil {
				return err
			}
		}
		conf.set("judge", old.Role)
		k.env.set("DENDRA_INSTALL_ARGS", old.Args)
		k.env.set("COMPOSE_PROFILES", old.Profiles)
		if err := conf.save(); err != nil {
			return err
		}
		if err := k.env.save(); err != nil {
			return err
		}
		if old.EngineRunning {
			if err := checked(k.compose("--profile", "judge", "up", "-d", "--no-deps", "ollama-cpu")); err != nil {
				return err
			}
		}
		if err := k.recreateMiner(); err != nil {
			return err
		}
		if !old.EngineRunning {
			if err := checked(k.compose("--profile", "judge", "stop", "judge-model-init", "ollama-cpu")); err != nil {
				return err
			}
		}
		return os.Remove(marker)
	}
	// Even recovery checks the project and the mount of any container it will replace.
	id, container, err := k.service("miner", true)
	if err != nil {
		return err
	}
	receipt, err := os.ReadFile(filepath.Join(k.dir, "miner-image"))
	if err != nil || string(receipt) != image+"\n" {
		return errors.New("the miner image differs from the signed installation receipt")
	}
	if !minerGoDigest.MatchString(image) || (container != nil && container.Config.Image != image) {
		return errors.New("the miner image differs from the installed digest")
	}
	if err := k.checkComposeImage("miner", image); err != nil {
		return err
	}
	if b, err := os.ReadFile(marker); err == nil {
		var old judgeChange
		if json.Unmarshal(b, &old) != nil || (old.Role != "on" && old.Role != "off" && old.Role != "auto") || old.Args == "" {
			return errors.New("unreadable pending judge switch")
		}
		if err := restore(old); err != nil {
			return fmt.Errorf("restore interrupted judge switch: %w", err)
		}
		id, _, err = k.service("miner", true)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if id == "" {
		return errors.New("the installed miner is not running")
	}
	if role == "off" && k.env.values["DENDRA_GPU"] != "on" {
		return errors.New("the judge is the only role on this machine")
	}
	args, err := judgeArgs(k.env.values["DENDRA_INSTALL_ARGS"], role)
	if err != nil {
		return err
	}
	cpu, _, err := k.service("ollama-cpu", true)
	if err != nil {
		return err
	}
	old := judgeChange{conf.values["judge"], k.env.values["DENDRA_INSTALL_ARGS"], k.env.values["COMPOSE_PROFILES"], cpu != ""}
	if old.Role != "on" && old.Role != "off" && old.Role != "auto" {
		return errors.New("unreadable installed judge role")
	}
	if old.Profiles != "" && old.Profiles != "judge" {
		return errors.New("unexpected installed Compose profiles")
	}
	if role == "on" {
		if engine, ok := conf.values["judge_engine"]; ok && engine != "http://ollama-cpu:11434" {
			return errors.New("the configured judge must use the CPU engine whose weights the kit verifies")
		}
		if err := k.judgeResources(); err != nil {
			// The installer's disk and survey floors govern a first seat. An existing
			// seat can retain its worker after the daemon and the chain confirm it.
			if !old.EngineRunning || old.Role == "off" || !k.docker("exec", id, "dendra-miner", "judge-check", "seated").ok() {
				return err
			}
		}
		if err := checked(k.compose("run", "--rm", "--no-deps", "-T", "miner", "judge-check", "ram", k.env.values["DENDRA_NODE_MODE"])); err != nil {
			return err
		}
	}
	if role == "off" {
		if err := checked(k.docker("exec", id, "dendra-miner", "judge-check", "withdraw")); err != nil {
			return err
		}
	}
	b, err := json.Marshal(old)
	if err != nil {
		return err
	}
	if err = writeAtomic(marker, b, 0600); err != nil {
		return err
	}
	if role == "on" {
		err = checked(k.compose("--profile", "judge", "up", "-d", "--no-deps", "ollama-cpu"))
		if err == nil {
			err = checked(k.compose("--profile", "judge", "run", "--rm", "--no-deps", "-T", "judge-model-init"))
		}
		if err == nil {
			err = checked(k.compose("run", "--rm", "--no-deps", "-T", "miner", "judge-check", "model"))
		}
		if err != nil {
			if !old.EngineRunning {
				if cleanup := checked(k.compose("--profile", "judge", "stop", "ollama-cpu")); cleanup != nil {
					return errors.Join(err, cleanup)
				}
			}
			return errors.Join(err, os.Remove(marker))
		}
	}
	profile := ""
	if role == "on" {
		profile = "judge"
	}
	conf.set("judge", role)
	k.env.set("COMPOSE_PROFILES", profile)
	k.env.set("DENDRA_INSTALL_ARGS", args)
	if err = conf.save(); err == nil {
		err = k.env.save()
	}
	if err == nil {
		err = k.recreateMiner()
	}
	if err == nil && role == "off" {
		err = checked(k.compose("--profile", "judge", "stop", "judge-model-init", "ollama-cpu"))
	}
	if err != nil {
		return errors.Join(err, restore(old))
	}
	return os.Remove(marker)
}
