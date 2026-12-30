package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	Limits               *judgeLimits `json:",omitempty"`
}

type judgeLimits struct{ CPUs, Memory string }

func (k *installedMiner) measureJudgeLimits() (judgeLimits, error) {
	pct := k.env.values["DENDRA_JUDGE_CPU_PCT"]
	if pct == "" {
		pct = "75"
	}
	r := runCmd(k.kitDir, nil, time.Minute, "bash", "-ec", `source "$1"
kit_judge_cpus "$2"
kit_ram_mb MemTotal
kit_ram_mb MemAvailable`, "judge-limits", filepath.Join(k.kitDir, "hardware-policy.sh"), pct)
	unread := errors.New("the judge CPU and memory limits could not be measured")
	fields := strings.Fields(r.text())
	if !r.ok() || len(fields) != 3 {
		return judgeLimits{}, unread
	}
	cpus, cpuErr := strconv.ParseUint(fields[0], 10, 32)
	total, totalErr := strconv.ParseUint(fields[1], 10, 32)
	available, availableErr := strconv.ParseUint(fields[2], 10, 32)
	if cpuErr != nil || totalErr != nil || availableErr != nil || cpus == 0 || available < 6 || available > total {
		return judgeLimits{}, unread
	}
	// Keep the same host reserve as the installer.
	if total > 2048 {
		available = min(available, total-2048)
	}
	return judgeLimits{strconv.FormatUint(cpus, 10), strconv.FormatUint(available, 10) + "m"}, nil
}

func (k *installedMiner) recreateMiner() error {
	return checked(k.compose("up", "-d", "--no-deps", "--no-build", "--force-recreate", "miner"))
}

var windowsDrivePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
var drvfsOption = regexp.MustCompile(`(^|,)aname=drvfs([;,]|$)`)

func runningWSL() (bool, error) {
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	name := strings.ToLower(string(kernel))
	return strings.Contains(name, "microsoft") || strings.Contains(name, "wsl"), err
}

func windowsDrive(settings map[string]string, fallback string) (string, error) {
	// The Desktop installer may keep the WSL distribution's drive for a later reinstall.
	path, recorded := settings["DENDRA_DOCKER_DESKTOP_MOUNT"]
	if !recorded {
		path, recorded = settings["DENDRA_WSL_HOST_MOUNT"]
	}
	if !recorded {
		path = fallback
		if path == "" {
			path = "/mnt/c"
		}
	}
	if !windowsDrivePath.MatchString(path) {
		return path, fmt.Errorf("invalid Windows drive path %q", path)
	}
	mount := runCmd("", nil, time.Minute, "findmnt", "-rn", "-M", path, "-o", "FSTYPE,SOURCE,OPTIONS")
	row := mount.text()
	fields := strings.Fields(row)
	if !mount.ok() || strings.Contains(row, "\n") || len(fields) != 3 ||
		(fields[0] != "drvfs" && (fields[0] != "9p" || !drvfsOption.MatchString(fields[2]))) {
		return path, fmt.Errorf("cannot read a Windows drive mounted at %s", path)
	}
	clean := strings.ToLower(filepath.Clean(path))
	if drive, ok := strings.CutPrefix(clean, "/mnt/"); ok && len(drive) == 1 &&
		strings.Contains("abcdefghijklmnopqrstuvwxyz", drive) && !strings.HasPrefix(strings.ToLower(fields[1]), drive+":") {
		return path, fmt.Errorf("the Windows drive mounted at %s has source %s", path, fields[1])
	}
	return path, nil
}

// The host sees Docker's data disk and the CPU engine's share of available memory.
func (k *installedMiner) judgeResources() error {
	disk := k.docker("info", "--format", "{{.DockerRootDir}}")
	if err := checked(disk); err != nil {
		return err
	}
	path := disk.text()
	wsl, err := runningWSL()
	if err != nil {
		return err
	}
	if wsl {
		path, err = windowsDrive(k.env.values, "")
		if err != nil {
			return err
		}
	}
	if !filepath.IsAbs(path) {
		return errors.New("unreadable Docker data directory")
	}
	free := runCmd(k.repo, nil, time.Minute, "df", "-BG", "--output=avail", "--", path)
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
	marker := filepath.Join(k.dir, ".judge-switch.pending")
	image := k.env.values["DENDRA_MINER_GO_IMAGE"]
	id, err := k.recoverJudge(marker, image)
	if err != nil {
		return err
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
	old := judgeChange{
		Role: k.config.values["judge"], Args: k.env.values["DENDRA_INSTALL_ARGS"],
		Profiles: k.env.values["COMPOSE_PROFILES"], EngineRunning: cpu != "",
	}
	if old.Role != "on" && old.Role != "off" && old.Role != "auto" {
		return errors.New("unreadable installed judge role")
	}
	if old.Profiles != "" && old.Profiles != "judge" {
		return errors.New("unexpected installed Compose profiles")
	}
	var measured judgeLimits
	if role == "on" {
		measured, err = k.prepareJudge(id, image, &old)
		if err != nil {
			return err
		}
	}
	if role == "off" {
		if err := checked(k.docker("exec", id, "dendra-miner", "judge-check", "withdraw")); err != nil {
			return fmt.Errorf("the judge could not confirm withdrawal from the jury\n%w", err)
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
		if err := k.startJudgeEngine(); err != nil {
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
	k.config.set("judge", role)
	k.env.set("COMPOSE_PROFILES", profile)
	k.env.set("DENDRA_INSTALL_ARGS", args)
	if old.Limits != nil {
		k.env.set("DENDRA_JUDGE_CPUS", measured.CPUs)
		k.env.set("DENDRA_JUDGE_MEMORY", measured.Memory)
	}
	if err = k.config.save(); err == nil {
		err = k.env.save()
	}
	if err == nil {
		err = k.recreateMiner()
	}
	if err == nil && role == "off" {
		err = checked(k.compose("--profile", "judge", "stop", "judge-model-init", "ollama-cpu"))
	}
	if err != nil {
		return errors.Join(fmt.Errorf("the kit could not apply the judge setting\n%w", err), k.restoreJudge(marker, image, old))
	}
	return os.Remove(marker)
}

func (k *installedMiner) recoverJudge(marker, image string) (string, error) {
	// Even recovery checks the project and the mount of any container it will replace.
	id, container, err := k.service("miner", true)
	if err != nil {
		return "", err
	}
	receipt, err := os.ReadFile(filepath.Join(k.dir, "miner-image"))
	if err != nil || string(receipt) != image+"\n" {
		return "", errors.New("the miner image differs from the signed installation receipt")
	}
	if !minerGoDigest.MatchString(image) || (container != nil && container.Config.Image != image) {
		return "", errors.New("the miner image differs from the installed digest")
	}
	if err := k.checkComposeImage("miner", image); err != nil {
		return "", err
	}
	if b, err := os.ReadFile(marker); err == nil {
		var old judgeChange
		if json.Unmarshal(b, &old) != nil || (old.Role != "on" && old.Role != "off" && old.Role != "auto") || old.Args == "" {
			return "", errors.New("unreadable pending judge switch")
		}
		recorded, oldErr := judgeArgs(old.Args, "off")
		installed, newErr := judgeArgs(k.env.values["DENDRA_INSTALL_ARGS"], "off")
		if oldErr != nil || newErr != nil || recorded != installed {
			return "", errors.New("the pending judge switch belongs to a different installation")
		}
		if err := k.restoreJudge(marker, image, old); err != nil {
			return "", fmt.Errorf("restore interrupted judge switch: %w", err)
		}
		id, _, err = k.service("miner", true)
		if err != nil {
			return "", err
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if id == "" {
		return "", errors.New("the installed miner is not running")
	}
	return id, nil
}

func (k *installedMiner) restoreJudge(marker, image string, old judgeChange) error {
	if old.Role != "on" && k.config.values["judge"] == "on" {
		if err := k.withdrawRunning(image); err != nil {
			return err
		}
	}
	k.config.set("judge", old.Role)
	k.env.set("DENDRA_INSTALL_ARGS", old.Args)
	k.env.set("COMPOSE_PROFILES", old.Profiles)
	if old.Limits != nil {
		k.env.set("DENDRA_JUDGE_CPUS", old.Limits.CPUs)
		k.env.set("DENDRA_JUDGE_MEMORY", old.Limits.Memory)
	}
	if err := k.config.save(); err != nil {
		return err
	}
	if err := k.env.save(); err != nil {
		return err
	}
	if old.Limits != nil {
		if err := k.checkComposeImage("miner", image); err != nil {
			return err
		}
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

// Save the previous limits in the journal only when replacing them.
func (k *installedMiner) prepareJudge(id, image string, old *judgeChange) (judgeLimits, error) {
	var measured judgeLimits
	var err error

	if engine, ok := k.config.values["judge_engine"]; ok && engine != "http://ollama-cpu:11434" {
		return judgeLimits{}, errors.New("the configured judge must use the CPU engine whose weights the kit verifies")
	}
	if err := k.judgeResources(); err != nil {
		// The installer's disk and survey floors govern a first seat. An existing
		// seat can retain its worker after the daemon and the chain confirm it.
		if !old.EngineRunning || old.Role == "off" || !k.docker("exec", id, "dendra-miner", "judge-check", "seated").ok() {
			return judgeLimits{}, err
		}
	}
	saved := judgeLimits{k.env.values["DENDRA_JUDGE_CPUS"], k.env.values["DENDRA_JUDGE_MEMORY"]}
	if saved.CPUs == "" || saved.Memory == "" {
		measured, err = k.measureJudgeLimits()
		if err != nil {
			return judgeLimits{}, err
		}
		old.Limits = &saved
		if err := k.checkComposeImage("miner", image, "DENDRA_JUDGE_CPUS="+measured.CPUs, "DENDRA_JUDGE_MEMORY="+measured.Memory); err != nil {
			return judgeLimits{}, err
		}
	}
	if err := checked(k.compose("run", "--rm", "--no-deps", "-T", "miner", "judge-check", "ram", k.env.values["DENDRA_NODE_MODE"])); err != nil {
		return judgeLimits{}, fmt.Errorf("the judge memory check failed\n%w", err)
	}
	return measured, nil
}

func (k *installedMiner) startJudgeEngine() error {
	if err := checked(k.compose("--profile", "judge", "up", "-d", "--no-deps", "ollama-cpu")); err != nil {
		return fmt.Errorf("the judge engine could not start\n%w", err)
	}
	if err := checked(k.compose("--profile", "judge", "run", "--rm", "--no-deps", "-T", "judge-model-init")); err != nil {
		return fmt.Errorf("the judge model download failed\n%w", err)
	}
	if err := checked(k.compose("run", "--rm", "--no-deps", "-T", "miner", "judge-check", "model")); err != nil {
		return fmt.Errorf("the judge model verification failed\n%w", err)
	}
	return nil
}
