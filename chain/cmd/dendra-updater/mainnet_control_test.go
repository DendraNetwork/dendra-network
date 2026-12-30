package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

const controlDocker = `#!/bin/bash
set -eu
cd "$WORLD"
echo "$*" >> calls
case $1 in
info) echo "$WORLD";;
compose)
  [[ -z ${DENDRA_MINER_GO_IMAGE+x} && -z ${COMPOSE_PROJECT_NAME+x} ]] || exit 92
  if [[ " $* " == *" -f - "* ]]; then cat > frozen; fi
  while [[ $2 != config && $2 != ps && $2 != up && $2 != stop && $2 != run ]]; do shift; done
  shift
  case $1 in
  config) ref=$(sed -n 's/^DENDRA_NODE_GO_IMAGE=//p' "$WORLD/.env"); if [[ -n ${DENDRA_NODE_GO_IMAGE:-} ]]; then ref=$DENDRA_NODE_GO_IMAGE; fi; if [[ -e wrong-compose ]]; then ref=untested:latest; fi; miner=$(sed -n 's/^DENDRA_MINER_GO_IMAGE=//p' "$WORLD/.env"); if [[ -e wrong-miner-compose ]]; then miner=unverified:latest; fi; suffix=$(sed -n 's/^DENDRA_SLOT_SUFFIX=//p' "$WORLD/.env"); sec=$(sed -n 's/^DENDRA_SECRETS_DIR=//p' "$WORLD/.env")
    cpus=${DENDRA_JUDGE_CPUS:-$(sed -n 's/^DENDRA_JUDGE_CPUS=//p' .env)}
    memory=${DENDRA_JUDGE_MEMORY:-$(sed -n 's/^DENDRA_JUDGE_MEMORY=//p' .env)}
    nodevol=dendra-mainnet-node-data
    if [[ -f node-only ]]; then nodevol=dendra-mainnet-node-only-data; fi
    if [[ -e wrong-volume ]]; then nodevol=another-home; fi
    printf '{"services":{"node":{"image":"%s","volumes":[{"type":"volume","source":"node-data","target":"/data/state"}]},"miner":{"image":"%s","volumes":[{"type":"volume","source":"miner-keys","target":"/data/keys"},{"type":"bind","source":"%s","target":"/run/dendra-secrets","read_only":true},{"type":"bind","source":"%s/dendra-miner.conf","target":"/data/config/dendra-miner.conf","read_only":true}]},"ollama-cpu":{"cpus":"%s","mem_limit":"%s"}},"volumes":{"miner-keys":{"name":"dendra-mainnet%s-miner-keys"},"node-data":{"name":"%s"}}}' "$ref" "$miner" "$sec" "$WORLD" "${cpus:-0.01}" "${memory:-6m}" "$suffix" "$nodevol"
    if [[ -e race ]]; then sed -i 's/^DENDRA_NODE_GO_IMAGE=.*/DENDRA_NODE_GO_IMAGE=wrong/' .env; fi;;
  ps) case ${!#} in miner) if [[ ! -e no-miner ]]; then echo minerid; fi;; node) if [[ ! -e no-node ]]; then echo nodeid; fi;; ollama-cpu) test ! -f cpu || echo ollama-cpuid;; esac;;
  up) case ${!#} in node) test ! -e fail-up || exit 1; if [[ -f frozen ]]; then python3 -c 'import json; print(json.load(open("frozen"))["services"]["node"]["image"])' > node-image; elif [[ -e race ]]; then echo changed-after-render > node-image; else sed -n 's/^DENDRA_NODE_GO_IMAGE=//p' .env > node-image; fi; echo 17 > CONSENSUS_EPOCH;; ollama-cpu) cp frozen judge-start; touch cpu;; miner) if [[ -e fail-miner-once ]]; then rm fail-miner-once; exit 1; fi; rm -f no-miner; cp dendra-miner.conf live;; *) exit 99;; esac;;
  run) case ${!#} in on|off) test ! -e fail-ram;; model) test ! -e fail-model;; judge-model-init) test ! -e fail-init;; *) exit 99;; esac;;
  stop) rm -f cpu;;
  esac;;
inspect)
  service=${2%id}; running=true; status=running
  if [[ $service = node && -f clean-stop ]]; then running=false; status=exited; fi
  if [[ $service = node && -f created ]]; then running=false; status=created; fi
  ref=$(cat node-image)
  keyvol=dendra-mainnet-miner-keys; secdir="$WORLD/secrets"
  [[ ! -e live-wrong-keys ]] || keyvol=dendra-mainnet-g1-miner-keys
  [[ ! -e live-wrong-secrets ]] || secdir="$WORLD/gpu/1/secrets"
  workdir="$REPO/deploy/mainnet-miner"; project=dendra-miner-mainnet; nodevol=dendra-mainnet-node-data
  if [[ -f node-only ]]; then workdir="$WORLD"; project=dendra-mainnet-node; nodevol=dendra-mainnet-node-only-data; fi
  printf '[{"Config":{"Image":"%s","Labels":{"com.docker.compose.project.working_dir":"%s","com.docker.compose.project":"%s","com.docker.compose.service":"%s"}},"State":{"Running":%s,"Status":"%s","ExitCode":0},"Mounts":[{"Source":"%s/dendra-miner.conf","Destination":"/data/config/dendra-miner.conf"},{"Source":"%s","Destination":"/run/dendra-secrets"},{"Name":"%s","Destination":"/data/keys"},{"Name":"%s","Destination":"/data/state"}]}]' "$ref" "$workdir" "$project" "$service" "$running" "$status" "$WORLD" "$secdir" "$keyvol" "$nodevol";;
cp) f=${2##*/}; test -f "$f" || { echo "Could not find the file ${2#*:} in container" >&2; exit 1; }; tar -cf - "$f";;
pull|volume) :;;
run) [[ ${!#} = node-halt-record ]]; test ! -f foreign-home; cat upgrade-info.json;;
start) rm -f created;;
exec)
  shift 2
  case "$*" in
  *"upgrade applied"*) cat applied;;
  *"upgrade plan"*) test -s plan; cat plan;;
  *"judge-check withdraw"*) test ! -e seat-held;;
  *"judge-check seated"*) test -e seated;;
  *judge-check*) case "$*" in *model*) test ! -e fail-model;; *) test ! -e fail-ram;; esac;;
  *) exit 98;;
  esac;;
*) exit 97;;
esac`

type controlFixture struct {
	t              *testing.T
	dir, repo, pin string
	newPatch       bool
	verifies       int
	reject         bool
	nodeOnly       bool
}

func (w *controlFixture) write(name, value string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(value), 0600); err != nil {
		w.t.Fatal(err)
	}
}
func (w *controlFixture) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(w.dir, name))
	return string(b)
}
func (w *controlFixture) run(action string) error {
	return controlInstalled(w.repo, w.dir, action, w.nodeOnly, func(repo, sha, plan, tag string) (*imagePinResult, error) {
		w.verifies++
		if w.reject || repo != w.repo || sha != strings.Repeat("a", 64) || plan != "epoch-17-change" {
			return nil, fmt.Errorf("release refused")
		}
		if w.newPatch && tag == "" {
			return &imagePinResult{Tag: "v1.1.1", Reference: "ghcr.io/dendranetwork/dendra-miner-go@sha256:" + strings.Repeat("3", 64)}, nil
		}
		return &imagePinResult{Tag: "v1.1.0", Reference: w.pin}, nil
	})
}
func newControlFixture(t *testing.T) *controlFixture {
	root := t.TempDir()
	repo := filepath.Join(root, "clone")
	dir := filepath.Join(root, "dendra")
	for _, p := range []string{dir, filepath.Join(repo, "deploy", "mainnet-miner"), filepath.Join(repo, "deploy", "networks")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	w := &controlFixture{t: t, dir: dir, repo: repo, pin: pinMinerGoRef}
	old := "ghcr.io/dendranetwork/dendra-miner-go@sha256:" + strings.Repeat("1", 64)
	w.write(".env", fmt.Sprintf("DENDRA_NETWORK=mainnet\nDENDRA_GPU=on\nDENDRA_MINER_GO_IMAGE=%s\nDENDRA_NODE_MODE=on\nDENDRA_MINER_CONF=%s/dendra-miner.conf\nDENDRA_INSTALL_ARGS=--network mainnet --wallet kept\nDENDRA_RELEASE_SIGNERS_SHA256=%s\n", old, dir, strings.Repeat("a", 64)))
	w.write("dendra-miner.conf", "network=mainnet\njudge=off\nwallet=kept\n")
	w.write("plan", `{"plan":{"name":"epoch-17-change","height":"200"}}`)
	w.write("CONSENSUS_EPOCH", "16\n# previous epoch\n")
	w.write("node-image", old)
	w.write("miner-image", old+"\n")
	w.write(".env", w.read(".env")+"DENDRA_SECRETS_DIR="+dir+"/secrets\n")
	w.write("applied", "{}")
	policy, err := os.ReadFile("../../../deploy/mainnet-miner/hardware-policy.sh")
	if err != nil {
		t.Fatal(err)
	}
	policy = append(policy, []byte(`export DENDRA_SURVEY_PROC_ROOT="$WORLD" DENDRA_MEMINFO="$WORLD/meminfo"`+"\n")...)
	if err := os.WriteFile(filepath.Join(repo, "deploy", "mainnet-miner", "hardware-policy.sh"), policy, 0600); err != nil {
		t.Fatal(err)
	}
	var cpuinfo strings.Builder
	for core := range 10 {
		fmt.Fprintf(&cpuinfo, "physical id : 0\ncore id : %d\n\n", core)
	}
	w.write("cpuinfo", cpuinfo.String())
	w.write("meminfo", fmt.Sprintf("MemTotal: %d kB\nMemAvailable: %d kB\n", 27000*1024, 26000*1024))
	if err := os.WriteFile(filepath.Join(repo, "deploy", "hw_probe.sh"), []byte(`if [[ -f $WORLD/no-memory ]]; then echo '{"judge_mode":"impossible","room_quiet_mb":1,"judge_footprint_mb":19500}'; else echo '{"judge_mode":"resident","room_quiet_mb":35000,"judge_footprint_mb":19500}'; fi`), 0600); err != nil {
		t.Fatal(err)
	}
	w.write("df", "#!/bin/sh\nif [ -e \"$WORLD/no-disk\" ]; then echo 1G; else echo 90G; fi\n")
	os.Chmod(filepath.Join(dir, "df"), 0700)
	if err := os.WriteFile(filepath.Join(dir, "findmnt"), []byte("#!/bin/sh\n[ \"$3\" = /mnt/c ] && echo 'drvfs C: rw'\n"), 0700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(repo, "deploy/networks/mainnet.conf"), []byte("chain_id=dendra\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(controlDocker), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORLD", dir)
	t.Setenv("REPO", repo)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DENDRA_MINER_GO_IMAGE", "foreign")
	t.Setenv("COMPOSE_PROJECT_NAME", "foreign")
	return w
}

func TestMainnetWatchAcrossHalt(t *testing.T) {
	t.Run("miner kit", func(t *testing.T) {
		checkMainnetWatchAcrossHalt(t, false)
	})
	t.Run("standalone node", func(t *testing.T) {
		checkMainnetWatchAcrossHalt(t, true)
	})
}

func checkMainnetWatchAcrossHalt(t *testing.T, nodeOnly bool) {
	t.Helper()
	w := newControlFixture(t)
	if nodeOnly {
		w.nodeOnly = true
		w.write("node-only", "")
		w.write(".env", w.read(".env")+"NODE_RELEASE=v1.0.4\nNODE_EPOCH=16\n")
	}
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read("calls"), "pull "+w.pin) || strings.Contains(w.read(".env"), "DENDRA_NODE_GO_IMAGE=") {
		t.Fatal("the plan must stage the image without switching")
	}
	w.write("plan", "{}")
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.read(".env"), "DENDRA_NODE_GO_IMAGE=") {
		t.Fatal("cancelled plan switched the node")
	}
	w.write("plan", `{"plan":{"name":"epoch-17-change","height":"200"}}`)
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":199}`)
	if err := w.run("watch"); err == nil || strings.Contains(w.read(".env"), "DENDRA_NODE_GO_IMAGE=") {
		t.Fatal("mismatched halt accepted")
	}
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	w.reject = true
	if err := w.run("watch"); err == nil || strings.Contains(w.read(".env"), "DENDRA_NODE_GO_IMAGE=") {
		t.Fatal("refused release applied at halt")
	}
	w.reject = false
	w.write("clean-stop", "1")
	w.write("plan", "")
	w.write("fail-up", "1")
	if err := w.run("watch"); err == nil {
		t.Fatal("recreation failure not reported")
	}
	if err := os.Remove(filepath.Join(w.dir, "fail-up")); err != nil {
		t.Fatal(err)
	}
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(w.read("node-image")) != w.pin {
		t.Fatal("missed halt did not recover with the verified image")
	}
	os.Remove(filepath.Join(w.dir, "clean-stop"))
	w.write("applied", `{"height":"201"}`)
	if err := w.run("watch"); err == nil {
		t.Fatal("wrong applied height confirmed")
	}
	w.write("applied", `{"height":"200","error":"unreadable"}`)
	if err := w.run("watch"); err == nil {
		t.Fatal("unreadable applied response confirmed")
	}
	w.write("applied", `{"height":"200"}`)
	w.write("plan", "{}")
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read("node-upgrade.json"), `"Tag":"v1.1.0"`) {
		t.Fatal("the applied release tag was not recorded")
	}
	before := strings.Count(w.read("calls"), "up -d")
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if strings.Count(w.read("calls"), "up -d") != before || strings.Contains(w.read("calls"), "force-recreate miner") {
		t.Fatal("confirmed upgrade restarted a service")
	}
	if nodeOnly {
		calls := w.read("calls")
		if strings.Contains(calls, "mainnet-miner/docker-compose") {
			t.Fatal("standalone node control loaded the miner kit")
		}
		for _, want := range []string{
			"compose -p dendra-mainnet-node --project-directory " + w.dir,
			"-f " + filepath.Join(w.dir, "releases/v1.0.4/docker-compose.yml"),
			"volume inspect dendra-mainnet-node-only-data",
			"source=dendra-mainnet-node-only-data,target=/data/state,readonly",
		} {
			if !strings.Contains(calls, want) {
				t.Fatalf("standalone node control did not use %q", want)
			}
		}
		if err := w.run("release-epoch"); err != nil {
			t.Fatal(err)
		}
		w.write("applied", `{"height":"201"}`)
		if err := w.run("release-epoch"); err == nil {
			t.Fatal("daily update accepted an unconfirmed migration")
		}
	}
}

func TestNodeReleaseEpochUsesAppliedLocalRecord(t *testing.T) {
	for _, test := range []struct {
		name, epoch, imageEpoch, applied string
		wantError                        bool
	}{
		{name: "revoked after applying", epoch: "17", imageEpoch: "17", applied: "200"},
		{name: "two watched upgrades", epoch: "18", imageEpoch: "18", applied: "200"},
		{name: "older image", epoch: "15", imageEpoch: "15", applied: "200", wantError: true},
		{name: "same epoch", epoch: "16", imageEpoch: "16", applied: "200", wantError: true},
		{name: "mismatched running epoch", epoch: "17", imageEpoch: "16", applied: "200", wantError: true},
		{name: "missing application", epoch: "17", imageEpoch: "17", applied: "0", wantError: true},
		{name: "different running digest", epoch: "17", imageEpoch: "17", applied: "200", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newControlFixture(t)
			w.nodeOnly = true
			w.reject = true
			w.write("node-only", "")
			w.write(".env", w.read(".env")+"NODE_RELEASE=v1.0.4\nNODE_EPOCH=16\nDENDRA_NODE_GO_IMAGE="+w.pin+"\n")
			w.write("node-upgrade.json", fmt.Sprintf(`{"Plan":{"Name":"epoch-%s-change","Height":200},"Tag":"v1.1.0","Image":%q,"Phase":"applied"}`, test.epoch, w.pin))
			if test.name != "different running digest" {
				w.write("node-image", w.pin)
			}
			w.write("CONSENSUS_EPOCH", test.imageEpoch)
			w.write("applied", fmt.Sprintf(`{"height":%q}`, test.applied))
			if err := w.run("release-epoch"); (err != nil) != test.wantError {
				t.Fatalf("release-epoch error = %v, want error %t", err, test.wantError)
			}
			if w.verifies != 0 {
				t.Fatal("local epoch confirmation attempted to select a release")
			}
		})
	}
}

func TestMainnetJudgeSwitchInPlace(t *testing.T) {
	w := newControlFixture(t)
	w.write(".env", w.read(".env")+"DENDRA_JUDGE_CPU_PCT=85\n")
	initial := w.read(".env")
	for _, failure := range []struct{ file, reason string }{
		{"fail-ram", "the judge memory check failed"},
		{"fail-init", "the judge model download failed"},
		{"fail-model", "the judge model verification failed"},
	} {
		w.write(failure.file, "1")
		if err := w.run("judge-on"); err == nil || !strings.HasPrefix(err.Error(), failure.reason+"\n") ||
			w.read(".env") != initial || !strings.Contains(w.read("dendra-miner.conf"), "judge=off") {
			t.Fatalf("%s left a seat, changed the installation or gave the wrong reason: %v", failure.file, err)
		}
		if _, err := os.Stat(filepath.Join(w.dir, "cpu")); !os.IsNotExist(err) {
			t.Fatalf("%s left the new engine running", failure.file)
		}
		os.Remove(filepath.Join(w.dir, failure.file))
	}
	if err := w.run("judge-on"); err != nil {
		t.Fatal(err)
	}
	var started struct {
		Services map[string]struct {
			CPUs   string
			Memory string `json:"mem_limit"`
		}
	}
	if err := json.Unmarshal([]byte(w.read("judge-start")), &started); err != nil {
		t.Fatal(err)
	}
	limits := started.Services["ollama-cpu"]
	if limits.CPUs != "8" || limits.Memory != "24952m" {
		t.Fatalf("the judge started with %s CPUs and %s of memory, want 8 CPUs and 24952m", limits.CPUs, limits.Memory)
	}
	env, err := loadKitSettings(filepath.Join(w.dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if env.values["DENDRA_JUDGE_CPUS"] != limits.CPUs || env.values["DENDRA_JUDGE_MEMORY"] != limits.Memory {
		t.Fatal("the measured limits were not saved for later starts")
	}
	if !strings.Contains(w.read("live"), "judge=on") || !strings.Contains(w.read(".env"), "--judge on") || !strings.Contains(w.read(".env"), "COMPOSE_PROFILES=judge") {
		t.Fatal("on was not applied to the live miner and replay options")
	}
	w.write(".env", strings.Replace(w.read(".env"), "DENDRA_GPU=on", "DENDRA_GPU=off", 1))
	if err := w.run("judge-off"); err == nil || !strings.Contains(w.read("live"), "judge=on") {
		t.Fatal("judge-only miner lost its role")
	}
	w.write(".env", strings.Replace(w.read(".env"), "DENDRA_GPU=off", "DENDRA_GPU=on", 1))
	if err := w.run("judge-off"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read("live"), "judge=off") || !strings.Contains(w.read(".env"), "--judge off") || strings.Contains(w.read(".env"), "COMPOSE_PROFILES=") {
		t.Fatal("off was not applied to the live miner and replay options")
	}
	if _, err := os.Stat(filepath.Join(w.dir, "cpu")); !os.IsNotExist(err) {
		t.Fatal("off left the judge engine running")
	}
}

func TestWindowsKitDisk(t *testing.T) {
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(string(kernel)), "microsoft") {
		t.Skip("the disk checks use the Windows mount only under WSL")
	}
	for _, tc := range []struct {
		name, settings, drive string
		refused               bool
	}{
		{name: "default", drive: "/mnt/c"},
		{name: "WSL drive", settings: "DENDRA_WSL_HOST_MOUNT=/mnt/d", drive: "/mnt/d"},
		{name: "Desktop drive", settings: "DENDRA_DOCKER_DESKTOP_MOUNT=/mnt/e", drive: "/mnt/e"},
		{name: "Desktop with a saved WSL drive", settings: "DENDRA_WSL_HOST_MOUNT=/mnt/d\nDENDRA_DOCKER_DESKTOP_MOUNT=/mnt/e", drive: "/mnt/e"},
		{name: "empty Desktop drive", settings: "DENDRA_WSL_HOST_MOUNT=/mnt/d\nDENDRA_DOCKER_DESKTOP_MOUNT=", refused: true},
		{name: "relative drive", settings: "DENDRA_WSL_HOST_MOUNT=mnt/d", refused: true},
		{name: "unmounted drive", settings: "DENDRA_DOCKER_DESKTOP_MOUNT=/mnt/f", refused: true},
		{name: "wrong drive", settings: "DENDRA_DOCKER_DESKTOP_MOUNT=/mnt/g", refused: true},
		{name: "unreadable drive", settings: "DENDRA_DOCKER_DESKTOP_MOUNT=/mnt/h", drive: "/mnt/h", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newControlFixture(t)
			w.write(".env", w.read(".env")+tc.settings+"\n")
			t.Setenv("DENDRA_WSL_HOST_MOUNT", "/mnt/g")
			t.Setenv("DENDRA_STAGE_MIN_FREE_MIB", "")
			for name, script := range map[string]string{
				"findmnt": `#!/bin/bash
case "$3" in
  /mnt/c) echo '9p C: rw,aname=drvfs;path=C:' ;;
  /mnt/d) echo 'drvfs D: rw' ;;
  /mnt/e) echo '9p E: rw,aname=drvfs;path=E:' ;;
  /mnt/g) echo 'drvfs D: rw' ;;
  /mnt/h) echo 'drvfs H: rw' ;;
  *) exit 1 ;;
esac
`,
				"df": `#!/bin/bash
printf '%s\n' "${!#}" >> "$WORLD/disk-paths"
case "$1" in
  -BG) echo 90G ;;
  -Pk) printf 'header\nfs 1 1 92160000 1%% /\n' ;;
  *) exit 1 ;;
esac
[[ ${!#} != /mnt/h ]]
`,
			} {
				if err := os.WriteFile(filepath.Join(w.dir, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			env, err := loadKitSettings(filepath.Join(w.dir, ".env"))
			if err != nil {
				t.Fatal(err)
			}
			k := installedMiner{repo: w.repo, kitDir: w.dir, env: env}
			if err := k.judgeResources(); (err != nil) != tc.refused {
				t.Errorf("judge disk check returned %v, want refusal %t", err, tc.refused)
			}
			r := runner{k: &kit{Dir: w.dir}}
			state, why, _, place, _ := r.stageDisk()
			wantState := "ok"
			if tc.refused {
				wantState = "unmeasured"
			}
			if state != wantState {
				t.Errorf("stage disk check returned %s for %s (%s), want %s", state, place, why, wantState)
			}
			var wantProbes string
			if tc.drive != "" {
				wantProbes = strings.Repeat(tc.drive+"\n", 2)
			}
			if probes := w.read("disk-paths"); probes != wantProbes {
				t.Errorf("disk probes %q, want %q", probes, wantProbes)
			}
		})
	}
}

func TestWatchAfterInterruptedContainerReplacement(t *testing.T) {
	w := newControlFixture(t)
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	w.write("fail-up", "1")
	if err := w.run("watch"); err == nil {
		t.Fatal("expected interrupted replacement")
	}
	w.newPatch = true
	w.write("no-node", "1")
	os.Remove(filepath.Join(w.dir, "fail-up"))
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":201}`)
	if err := w.run("watch"); err == nil {
		t.Fatal("a different volume halt authorized a restart")
	}
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	w.reject = true
	if err := w.run("watch"); err == nil {
		t.Fatal("resume accepted revoked release")
	}
	w.reject = false
	if err := w.run("watch"); err != nil || strings.TrimSpace(w.read("node-image")) != w.pin {
		t.Fatalf("resume: %v", err)
	}
}

func TestJudgeSwitchRecoversRecreationFailure(t *testing.T) {
	w := newControlFixture(t)
	env, err := loadKitSettings(filepath.Join(w.dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := loadKitSettings(filepath.Join(w.dir, "dendra-miner.conf"))
	if err != nil {
		t.Fatal(err)
	}
	w.write("fail-miner-once", "1")
	if err := w.run("judge-on"); err == nil {
		t.Fatal("recreation failure not reported")
	}
	afterEnv, err := loadKitSettings(env.path)
	if err != nil {
		t.Fatal(err)
	}
	afterConf, err := loadKitSettings(conf.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read("live"), "judge=off") || !maps.Equal(env.values, afterEnv.values) || !maps.Equal(conf.values, afterConf.values) {
		t.Fatal("failed recreation did not restore the previous role")
	}
	if err := w.run("judge-on"); err != nil {
		t.Fatal(err)
	}
}

func TestWatchChecksResolvedImage(t *testing.T) {
	w := newControlFixture(t)
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	w.write("wrong-compose", "1")
	before := w.read(".env")
	if err := w.run("watch"); err == nil || strings.Contains(w.read("calls"), "up -d") {
		t.Fatal("the resolved node image was not verified before startup")
	}
	if before != w.read(".env") || strings.Contains(w.read("node-upgrade.json"), "applying") {
		t.Fatal("unread render changed the installation")
	}
	if err := os.Remove(filepath.Join(w.dir, "wrong-compose")); err != nil {
		t.Fatal(err)
	}
	w.write("wrong-volume", "1")
	if err := w.run("watch"); err == nil || strings.Contains(w.read("calls"), "up -d") {
		t.Fatal("started the successor on a different volume")
	}
}

func TestWatchControlsBelongToThisKit(t *testing.T) {
	for _, variant := range []string{"foreign", "no miner", "no node mode", "locked", "interrupted kit", "unread plan", "epoch skip", "unclean evidence"} {
		t.Run(variant, func(t *testing.T) {
			w := newControlFixture(t)
			var wantError = true
			switch variant {
			case "foreign":
				t.Setenv("REPO", w.dir)
			case "no miner":
				w.write("no-miner", "1")
				wantError = false
			case "no node mode":
				w.write(".env", strings.Replace(w.read(".env"), "NODE_MODE=on", "NODE_MODE=off", 1))
				wantError = false
			case "locked":
				lock, err := os.Open(w.dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			case "interrupted kit":
				w.write(".kit-update.pending", "candidate=v1.0.1")
			case "unread plan":
				w.write("plan", `{"error":"unavailable"}`)
			case "epoch skip":
				w.write("CONSENSUS_EPOCH", "15")
			case "unclean evidence":
				w.write("upgrade-info.json", `{"name":"epoch-17-change","height":true}`)
			}
			err := w.run("watch")
			if (err != nil) != wantError || (w.verifies != 0) != (variant == "no miner") || strings.Contains(w.read("calls"), "up -d") {
				t.Fatalf("watch proceeded or misreported %s: %v", variant, err)
			}
		})
	}
}

func TestJudgeResumesInterruptedSwitch(t *testing.T) {
	w := newControlFixture(t)
	w.write(".judge-switch.pending", `{"Role":"off","Args":"--network mainnet --wallet kept","Profiles":"","EngineRunning":false}`)
	w.write("dendra-miner.conf", "network=mainnet\njudge=on\nwallet=kept\n")
	w.write("no-miner", "1")
	if err := w.run("judge-on"); err != nil || !strings.Contains(w.read("live"), "judge=on") {
		t.Fatalf("interrupted miner replacement: %v", err)
	}
}

func TestJudgeRejectsPendingSwitchFromOldWallet(t *testing.T) {
	w := newControlFixture(t)
	w.write(".judge-switch.pending", `{"Role":"on","Args":"--network mainnet --wallet OLD --judge on","Profiles":"judge","EngineRunning":true}`)
	installed := strings.Replace(w.read(".env"), "--wallet kept", "--wallet NEW --judge on", 1)
	w.write(".env", installed)
	w.write("dendra-miner.conf", "network=mainnet\njudge=on\nwallet=NEW\n")
	err := w.run("judge-on")
	if got := w.read(".env"); got != installed {
		t.Fatalf("recovery changed the installed wallet options: %s", got)
	}
	if err == nil || !strings.Contains(err.Error(), "pending judge switch belongs to a different installation") ||
		strings.Contains(w.read("calls"), "force-recreate") {
		t.Fatalf("stale recovery reached the miner or gave the wrong error: %v", err)
	}
}

func TestJudgeKeepsInstalledImage(t *testing.T) {
	w := newControlFixture(t)
	w.write(".env", strings.Replace(w.read(".env"), strings.TrimSpace(w.read("node-image")), w.pin, 1))
	if err := w.run("judge-on"); err == nil || strings.Contains(w.read("calls"), "force-recreate") {
		t.Fatal("switch replaced the miner with a different image")
	}
}

func TestWatchCleanExitRequiresSDKRecord(t *testing.T) {
	w := newControlFixture(t)
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	w.verifies = 0
	w.write("plan", "")
	w.write("clean-stop", "1")
	if err := w.run("watch"); err == nil || w.verifies != 0 {
		t.Fatal("unrelated clean exit restarted the node")
	}
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":"200"}`)
	if err := w.run("watch"); err != nil || strings.TrimSpace(w.read("node-image")) != w.pin {
		t.Fatalf("clean governed halt did not resume: %v", err)
	}
}

func TestJudgeChecksEffectiveConfiguration(t *testing.T) {
	w := newControlFixture(t)
	w.write("wrong-miner-compose", "1")
	if err := w.run("judge-on"); err == nil || strings.Contains(w.read("calls"), "up -d") {
		t.Fatal("judge switch admitted a different resolved miner image")
	}
	if err := os.Remove(filepath.Join(w.dir, "wrong-miner-compose")); err != nil {
		t.Fatal(err)
	}
	if err := w.run("judge-on"); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"ram", "model"} {
		if !strings.Contains(w.read("calls"), "run --rm --no-deps -T miner judge-check "+phase) {
			t.Fatalf("the %s check did not run with the next miner configuration", phase)
		}
	}
}

func TestJudgeSwitchReadsExistingSettings(t *testing.T) {
	w := newControlFixture(t)
	w.write("dendra-miner.conf", "  # An existing miner configuration.\n network = mainnet\n judge = off\n wallet = kept\n")
	if err := w.run("judge-on"); err != nil {
		t.Fatalf("switch refused valid miner settings: %v", err)
	}
	live := w.read("live")
	if strings.Contains(live, "judge = off") || !strings.Contains(live, "judge=on") || !strings.Contains(live, " wallet = kept") {
		t.Fatal("switch duplicated the role or changed an unrelated setting")
	}
}

func TestControlsRequireMainnetSettings(t *testing.T) {
	w := newControlFixture(t)
	w.write("dendra-miner.conf", "network=other\njudge=off\n")
	for _, action := range []string{"watch", "judge-on"} {
		if err := w.run(action); err == nil || w.read("calls") != "" {
			t.Fatalf("%s operated on a miner configured for another network", action)
		}
	}
}

func TestWatchUnknownAndForeignHalt(t *testing.T) {
	for _, variant := range []string{"unread", "offline mismatch", "foreign home", "render race", "created"} {
		t.Run(variant, func(t *testing.T) {
			w := newControlFixture(t)
			if err := w.run("watch"); err != nil {
				t.Fatal(err)
			}
			w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
			switch variant {
			case "unread":
				w.write("plan", "")
			case "offline mismatch":
				w.write("clean-stop", "1")
				w.write("plan", "")
				w.write("upgrade-info.json", `{"name":"epoch-17-change","height":199}`)
			case "foreign home":
				w.write("foreign-home", "1")
			case "render race":
				w.write("race", "1")
			case "created":
				if err := w.run("watch"); err != nil {
					t.Fatal(err)
				}
				w.write("created", "1")
			}
			err := w.run("watch")
			switch variant {
			case "render race":
				if err != nil || strings.TrimSpace(w.read("node-image")) != w.pin {
					t.Fatalf("started an unverified render: %v", err)
				}
			case "created":
				if err != nil || !strings.Contains(w.read("calls"), "start nodeid") {
					t.Fatalf("created node did not start: %v", err)
				}
			default:
				if err == nil || strings.Contains(w.read(".env"), "DENDRA_NODE_GO_IMAGE=") {
					t.Fatalf("%s authorized replacement", variant)
				}
			}
		})
	}
}

func TestJudgeBoundInstallation(t *testing.T) {
	for _, variant := range []string{"key volume", "secret directory", "live key volume", "live secret directory", "pending image", "withdrawal", "CPU", "UUID", "disk", "memory", "engine"} {
		t.Run(variant, func(t *testing.T) {
			w := newControlFixture(t)
			switch variant {
			case "disk":
				w.write("no-disk", "1")
			case "memory":
				w.write("no-memory", "1")
			case "engine":
				w.write("dendra-miner.conf", w.read("dendra-miner.conf")+"judge_engine=http://other:11434\n")
			case "live key volume":
				w.write("live-wrong-keys", "1")
			case "live secret directory":
				w.write("live-wrong-secrets", "1")
			case "key volume":
				w.write(".env", w.read(".env")+"DENDRA_SLOT_SUFFIX=-g1\n")
			case "secret directory":
				w.write(".env", strings.ReplaceAll(w.read(".env"), w.dir+"/secrets", w.dir+"/gpu/1/secrets"))
			case "pending image":
				w.write(".judge-switch.pending", `{"Role":"on","Args":"--judge on","Profiles":"judge","EngineRunning":true}`)
				w.write("no-miner", "1")
				w.write(".env", strings.ReplaceAll(w.read(".env"), strings.TrimSpace(w.read("node-image")), w.pin))
			case "withdrawal":
				w.write("seat-held", "1")
			case "CPU":
				w.write(".env", strings.ReplaceAll(w.read(".env"), "DENDRA_GPU=on", "DENDRA_GPU=none")+"DENDRA_MODEL_ENGINE=ollama-cpu\n")
			case "UUID":
				w.write(".env", w.read(".env")+"DENDRA_GPU_UUID=GPU-abcd\n")
			}
			action := "judge-on"
			if variant == "withdrawal" {
				action = "judge-off"
			}
			err := w.run(action)
			files := map[string]string{"CPU": "docker-compose.cpu.yml", "UUID": "docker-compose.card.yml"}
			if file := files[variant]; file != "" {
				if err != nil || !strings.Contains(w.read("calls"), file) {
					t.Fatalf("missing installer override %s: %v", file, err)
				}
				return
			}
			if err == nil || strings.Contains(w.read("calls"), "force-recreate") {
				t.Fatalf("%s allowed miner recreation", variant)
			}
		})
	}
}

func TestInstalledNodeReceipt(t *testing.T) {
	w := newControlFixture(t)
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if err := w.run("replay-pin"); err == nil {
		t.Fatal("installer admitted applying node")
	}
	w.write("applied", `{"height":"200"}`)
	if err := w.run("watch"); err != nil {
		t.Fatal(err)
	}
	if err := w.run("replay-pin"); err != nil {
		t.Fatal(err)
	}
	w.write("applied", `{"height":199}`)
	if err := w.run("replay-pin"); err == nil {
		t.Fatal("installer accepted different applied height")
	}
	w.write("applied", `{"height":"200"}`)
	w.reject = true
	if err := w.run("replay-pin"); err == nil {
		t.Fatal("installer accepted revoked node pin")
	}
}

func TestVoteBeforeSuccessorRelease(t *testing.T) {
	w := newControlFixture(t)
	w.reject = true
	if err := w.run("watch"); err == nil {
		t.Fatal("missing release accepted")
	}
	w.reject = false
	w.write("clean-stop", "1")
	w.write("plan", "")
	w.write("upgrade-info.json", `{"name":"epoch-17-change","height":200}`)
	if err := w.run("watch"); err != nil || strings.TrimSpace(w.read("node-image")) != w.pin {
		t.Fatalf("lost vote while waiting for the release: %v", err)
	}
}

func TestJudgeRollbackKeepsWorkingSeat(t *testing.T) {
	w := newControlFixture(t)
	w.write(".judge-switch.pending", `{"Role":"off","Args":"--judge off","Profiles":"","EngineRunning":false}`)
	w.write("dendra-miner.conf", "network=mainnet\njudge=on\n")
	w.write("seat-held", "1")
	if err := w.run("judge-off"); err == nil || strings.Contains(w.read("calls"), "--force-recreate") || !strings.Contains(w.read("dendra-miner.conf"), "judge=on") {
		t.Fatal("rollback stopped a worker with an outstanding seat")
	}
}

func TestNodePinThroughInstalledCompose(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("Docker Compose is unavailable")
	}
	kit, err := filepath.Abs("../../../deploy/mainnet-miner")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	var lines []string
	for key, value := range map[string]string{"DENDRA_NETWORK": "mainnet", "DENDRA_MINER_ID": "fixture", "DENDRA_MODEL_ID": "fixture", "DENDRA_NODE_MODE": "on", "DENDRA_MINER_CONF": filepath.Join(dir, "dendra-miner.conf"), "DENDRA_SECRETS_DIR": filepath.Join(dir, "secrets"), "DENDRA_UPNP_DIR": filepath.Join(dir, "upnp"), "DENDRA_MINER_GO_IMAGE": "ghcr.io/dendranetwork/dendra-miner-go@sha256:" + strings.Repeat("1", 64)} {
		t.Setenv(key, "")
		os.Unsetenv(key)
		lines = append(lines, key+"="+value)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := loadKitSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	k := installedMiner{kitDir: kit, dir: dir, env: settings}
	if err := k.checkComposeImage("node", pinMinerGoRef); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("DENDRA_MINER_GO_IMAGE=changed:latest\n"), 0600); err != nil {
		t.Fatal(err)
	}
	again := k.compose("--profile", "judge", "config", "--format", "json")
	if err := checked(again); err != nil {
		t.Fatal(err)
	}
	var first, second any
	if json.Unmarshal(k.project, &first) != nil || json.Unmarshal(again.Out, &second) != nil || !reflect.DeepEqual(first, second) {
		t.Fatal("the captured Compose project changed when read for startup")
	}
}

func TestExistingSeatSurvivesFirstSeatFloors(t *testing.T) {
	w := newControlFixture(t)
	w.write("no-memory", "1")
	w.write("seated", "1")
	w.write("dendra-miner.conf", "network=mainnet\njudge=on\n")
	w.write("cpu", "1")
	if err := w.run("judge-on"); err != nil {
		t.Fatalf("already declared worker refused first-seat resources: %v", err)
	}
}

func TestInstalledStageDrive(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("DENDRA_WSL_HOST_MOUNT", "/mnt/d")
	if err := os.WriteFile(filepath.Join(dir, "findmnt"), []byte("#!/bin/sh\ncase $3 in /mnt/d) echo 'drvfs D: rw' ;; /mnt/c) echo 'drvfs C: rw' ;; esac\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// Only the recorded settings name the drive: the environment of an old kit does not.
	got, err := windowsDrive(map[string]string{"DENDRA_NETWORK": "mainnet"}, "")
	if err != nil || got != "/mnt/c" {
		t.Errorf("mount = %q, %v, want /mnt/c", got, err)
	}
}
