package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type installedMiner struct {
	dir, repo, kitDir, nodeID string
	project                   []byte
	nodeOnly                  bool
	env, config               kitSettings
	resolve                   func(string, string, string, string) (*imagePinResult, error)
}

// Keep comments, ordering and settings owned by other parts of the installation.
type kitSettings struct {
	path   string
	lines  []string
	values map[string]string
	mode   os.FileMode
}

func loadKitSettings(path string) (kitSettings, error) {
	s := kitSettings{path: path, values: map[string]string{}}
	info, err := os.Lstat(path)
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() {
		return s, fmt.Errorf("%s is not a regular file", path)
	}
	s.mode = info.Mode().Perm()
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	s.lines = strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
	for _, line := range s.lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if _, dup := s.values[k]; !ok || k == "" || dup {
			return s, fmt.Errorf("invalid or duplicate setting %q in %s", k, path)
		}
		s.values[k] = strings.TrimSpace(v)
	}
	return s, nil
}

func (s *kitSettings) set(key, value string) {
	delete(s.values, key)
	var kept []string
	for _, line := range s.lines {
		name, _, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != key {
			kept = append(kept, line)
		}
	}
	if value != "" {
		s.values[key] = value
		kept = append(kept, key+"="+value)
	}
	s.lines = kept
}
func (s *kitSettings) save() error {
	return writeAtomic(s.path, []byte(strings.Join(s.lines, "\n")+"\n"), s.mode)
}

func controlInstalled(repo, dir, action string, nodeOnly bool, resolve func(string, string, string, string) (*imagePinResult, error)) error {
	// The executable runs one action. Compose must read this kit's environment
	// file, and Git must resolve refs and signatures in this clone.
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		if strings.HasPrefix(key, "GIT_") || strings.HasPrefix(key, "COMPOSE_") || strings.HasPrefix(key, "DENDRA_") {
			if err := os.Unsetenv(key); err != nil {
				return err
			}
		}
	}
	if err := os.Setenv("GIT_NO_REPLACE_OBJECTS", "1"); err != nil {
		return err
	}
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(repo) || !filepath.IsAbs(dir) {
		return errors.New("the clone and the chain directory must be absolute paths")
	}
	lockPath := filepath.Join(dir, ".kit-update.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	lockFD := int(lock.Fd())
	if action == "replay-pin" {
		held, e := os.Stat("/proc/self/fd/9")
		file, e2 := lock.Stat()
		if e == nil && e2 == nil && os.SameFile(held, file) {
			lockFD = 9
		}
	}
	if err = syscall.Flock(lockFD, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("kit update lock: %w", err)
	}
	installLock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer installLock.Close()
	if err = syscall.Flock(int(installLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("installation lock: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".kit-update.pending")); action != "replay-pin" && !os.IsNotExist(err) {
		return errors.New("a kit update needs to finish first")
	}
	decl, err := loadKitSettings(filepath.Join(repo, "deploy", "networks", "mainnet.conf"))
	if err != nil {
		return err
	}
	env, err := loadKitSettings(filepath.Join(dir, ".env"))
	if err != nil {
		return err
	}
	if decl.values["chain_id"] != filepath.Base(dir) || env.values["DENDRA_NETWORK"] != "mainnet" || env.values["DENDRA_MINER_CONF"] != filepath.Join(dir, "dendra-miner.conf") {
		return errors.New("the installation does not match the mainnet chain directory")
	}
	if action == "watch" && env.values["DENDRA_NODE_MODE"] == "off" {
		return nil
	}
	conf, err := loadKitSettings(env.values["DENDRA_MINER_CONF"])
	if err != nil {
		return err
	}
	if conf.values["network"] != "mainnet" {
		return errors.New("the miner settings do not select the mainnet")
	}
	k := installedMiner{config: conf, dir: dir, repo: repo, kitDir: filepath.Join(repo, "deploy", "mainnet-miner"), env: env, resolve: resolve, nodeOnly: nodeOnly}
	if nodeOnly {
		if !releaseTagRE.MatchString(env.values["NODE_RELEASE"]) {
			return errors.New("unreadable node-only release")
		}
		k.kitDir = dir
		switch action {
		case "watch":
			return k.watch()
		case "release-epoch":
			return k.releaseEpoch()
		default:
			return fmt.Errorf("unknown mainnet node action %q", action)
		}
	}
	switch action {
	case "replay-pin":
		return k.replayPin()
	case "watch":
		return k.watch()
	case "judge-on", "judge-off":
		return k.switchJudge(strings.TrimPrefix(action, "judge-"))
	default:
		return fmt.Errorf("unknown mainnet action %q", action)
	}
}

func (k *installedMiner) docker(args ...string) result {
	return k.dockerInput(nil, args...)
}
func (k *installedMiner) dockerInput(input []byte, args ...string) result {
	return runCmd(k.kitDir, input, 2*time.Hour, "docker", args...)
}
func (k *installedMiner) compose(args ...string) result {
	return k.composeWithPin(nil, args...)
}

func (k *installedMiner) composeProject() string {
	if k.nodeOnly {
		return "dendra-mainnet-node"
	}
	return "dendra-miner-mainnet"
}

func (k *installedMiner) nodeVolume() string {
	if k.nodeOnly {
		return "dendra-mainnet-node-only-data"
	}
	return "dendra-mainnet-node-data"
}

func (k *installedMiner) composeWithPin(settings []string, args ...string) result {
	files := []string{"compose", "-p", k.composeProject(), "--project-directory", k.kitDir}
	if k.project != nil {
		files = append(files, "--env-file", "/dev/null", "-f", "-")
		return k.dockerInput(k.project, append(files, args...)...)
	}
	files = append(files, "--env-file", k.env.path)
	if k.nodeOnly {
		files = append(files, "-f", filepath.Join(k.dir, "releases", k.env.values["NODE_RELEASE"], "docker-compose.yml"))
	} else {
		files = append(files, "-f", filepath.Join(k.kitDir, "docker-compose.yml"))
		if k.env.values["DENDRA_NODE_MODE"] == "on" {
			files = append(files, "-f", filepath.Join(k.kitDir, "docker-compose.node.yml"))
		}
		if k.env.values["DENDRA_GPU"] == "on" {
			file := "docker-compose.gpu.yml"
			if k.env.values["DENDRA_GPU_UUID"] != "" {
				file = "docker-compose.card.yml"
			}
			files = append(files, "-f", filepath.Join(k.kitDir, file))
		}
		if k.env.values["DENDRA_MODEL_ENGINE"] == "ollama-cpu" {
			files = append(files, "-f", filepath.Join(k.kitDir, "docker-compose.cpu.yml"))
		}
	}
	if len(settings) != 0 {
		command := append(append(settings, "docker"), files...)
		return runCmd(k.kitDir, nil, 2*time.Minute, "env", append(command, args...)...)
	}
	return k.docker(append(files, args...)...)
}
func checked(r result) error {
	if !r.ok() {
		return fmt.Errorf("command failed (%d): %s", r.Code, firstLines(r.both(), 3))
	}
	return nil
}

type installedContainer struct {
	Config struct {
		Image  string
		Labels map[string]string
	}
	State struct {
		Running bool
		Status  string
	}
	Mounts []struct{ Source, Destination, Name string }
}

func (k *installedMiner) service(name string, running bool) (string, *installedContainer, error) {
	r := k.compose("--profile", "judge", "ps", "-a", "-q", name)
	if err := checked(r); err != nil {
		return "", nil, err
	}
	id := r.text()
	if id == "" {
		return "", nil, nil
	}
	r = k.docker("inspect", id)
	if err := checked(r); err != nil {
		return "", nil, err
	}
	var items []installedContainer
	if err := json.Unmarshal(r.Out, &items); err != nil || len(items) != 1 {
		return "", nil, fmt.Errorf("unreadable %s container", name)
	}
	c := &items[0]
	l := c.Config.Labels
	if l["com.docker.compose.project.working_dir"] != k.kitDir || l["com.docker.compose.project"] != k.composeProject() || l["com.docker.compose.service"] != name {
		return "", nil, fmt.Errorf("%s belongs to a different installation", name)
	}
	if name == "miner" || name == "node" {
		conf, nodeData, keys, secrets := false, false, false, false
		for _, m := range c.Mounts {
			if m.Destination == "/data/config/dendra-miner.conf" {
				conf = m.Source == k.env.values["DENDRA_MINER_CONF"]
			}
			if m.Destination == "/data/keys" {
				keys = m.Name == "dendra-mainnet-miner-keys"
			}
			if m.Destination == "/run/dendra-secrets" {
				secrets = m.Source == filepath.Join(k.dir, "secrets")
			}
			if m.Destination == "/data/state" {
				nodeData = m.Name == k.nodeVolume()
			}
		}
		if !conf || name == "miner" && (!keys || !secrets) || name == "node" && !nodeData {
			return "", nil, fmt.Errorf("%s uses a different config or volume", name)
		}
	}
	if running && !c.State.Running {
		return "", nil, nil
	}
	return id, c, nil
}

func (k *installedMiner) checkComposeImage(service, pin string, settings ...string) error {
	k.project = nil
	if service == "node" {
		settings = append(settings, "DENDRA_NODE_GO_IMAGE="+pin)
	}
	rendered := k.composeWithPin(settings, "--profile", "judge", "config", "--format", "json")
	if err := checked(rendered); err != nil {
		return err
	}
	var project struct {
		Services map[string]struct {
			Image   string
			Volumes []struct {
				Type, Source, Target string
				ReadOnly             bool `json:"read_only"`
			}
		}
		Volumes map[string]struct{ Name string }
	}
	if json.Unmarshal(rendered.Out, &project) != nil || project.Services[service].Image != pin {
		return fmt.Errorf("compose does not resolve %s to the verified digest", service)
	}
	if service == "node" {
		var home bool
		for _, v := range project.Services["node"].Volumes {
			if v.Target == "/data/state" {
				home = v.Type == "volume" && !v.ReadOnly && project.Volumes[v.Source].Name == k.nodeVolume()
			}
		}
		if !home {
			return errors.New("compose does not mount the verified node home")
		}
	}
	if service == "miner" {
		var keys, secrets, config bool
		for _, v := range project.Services["miner"].Volumes {
			switch v.Target {
			case "/data/keys":
				keys = v.Type == "volume" && project.Volumes[v.Source].Name == "dendra-mainnet-miner-keys"
			case "/run/dendra-secrets":
				secrets = v.Type == "bind" && v.ReadOnly && v.Source == filepath.Join(k.dir, "secrets")
			case "/data/config/dendra-miner.conf":
				config = v.Type == "bind" && v.ReadOnly && v.Source == k.env.values["DENDRA_MINER_CONF"]
			}
		}
		if !keys || !secrets || !config {
			return errors.New("compose does not mount this slot's keys, passphrase and settings")
		}
	}
	k.project = rendered.Out
	return nil
}
