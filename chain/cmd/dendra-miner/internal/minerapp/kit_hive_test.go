//go:build linux

package minerapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKitHiveHelperGroup(t *testing.T) {
	prepare := func(t *testing.T, hooks string) kitSearchRig {
		t.Helper()
		s := newKitSearchRig(t)
		runner, err := os.ReadFile(filepath.Join(s.kit, "../hiveos/dendra/h-run.sh"))
		if err != nil {
			t.Fatal(err)
		}
		put(t, s.root, "h-run.sh", string(runner))
		// The runner sources the manifest after defining hr_install. End a refusal instead of waiting forever.
		put(t, s.root, "h-manifest.conf", `INSTALL=$1
shift
mkfifo gate || exit 96
ENVV=(DENDRA_HIVEOS=1 "BASH_ENV=$PWD/gate")
hr_wait() {
  echo "$*"
  exit 97
}
`+hooks+`
hr_install "$@"
exit "$_rc"
`)
		return s
	}

	// Bash opens the pipe after setsid. Hold it through the first real group check, then let the
	// helper finish before the next /proc read. Bash retains the status for the runner's wait.
	const fastExit = `source <(declare -f hr_leads_group | sed '1s/hr_leads_group/read_group/')
first=1
hr_leads_group() {
  if [ "$first" = 1 ]; then
    first=0
    exec 8>gate
    read_group "$1" || exit 98
    return 0
  fi
  echo 'unset BASH_ENV' >&8
  exec 8>&-
  wait "$1"
  echo "Helper exited with $?"
  read_group "$1"
}`
	t.Run("missing installation", func(t *testing.T) {
		s := prepare(t, fastExit)
		cards := filepath.Join(s.kit, "kit_update.sh")
		s.run(2, nil, "h-run.sh", cards, "--check-cards", "--network", "mainnet")
	})
	t.Run("search visit", func(t *testing.T) {
		s := prepare(t, fastExit)
		put(t, s.root, "web-search", "choice=off\n")
		s.run(0, nil, "h-run.sh", filepath.Join(s.kit, "search.sh"), s.root, "visit")
		if !strings.Contains(s.read("web-search.last"), "\nstate=off\n") {
			t.Fatal("the search visit did not record the local choice")
		}
	})
	t.Run("live helper in the wrong group", func(t *testing.T) {
		// Keep the helper on the pipe in the runner's group through all the startup probes.
		s := prepare(t, `setsid() {
  exec "$@"
}
sleep() {
  :
}`)
		cards := filepath.Join(s.kit, "kit_update.sh")
		s.run(97, nil, "h-run.sh", cards, "--check-cards", "--network", "mainnet")
	})
}

func TestKitHiveRestart(t *testing.T) {
	s := newKitSearchRig(t)
	home := t.TempDir()
	hooks := filepath.Join(s.kit, "../hiveos/dendra")
	kit := filepath.Join(home, "deploy/mainnet-miner")
	lib := filepath.Join(home, "lib")
	for _, dir := range []string{kit, lib, filepath.Join(home, "dendra-miner")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(s.root, filepath.Join(home, "dendra-miner/rig")); err != nil {
		t.Fatal(err)
	}
	// Assemble just the package files used at restart. Keep the rig marker inside the temporary home.
	copyFile := func(src, dst, name string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		body := string(data)
		if name == "h-run.sh" {
			body = strings.ReplaceAll(body, "/etc/dendra", "$HOME/etc/dendra")
		}
		put(t, dst, name, body)
	}
	for _, name := range []string{"h-run.sh", "h-config.sh"} {
		copyFile(hooks, home, name)
	}
	for _, name := range []string{"hive-slots.sh", "payout.py"} {
		copyFile(hooks, lib, name)
	}
	copyFile(s.kit, lib, "hardware-policy.sh")
	for _, name := range []string{"search.sh", "hardware-policy.sh", "card-slots.sh", "docker-compose.yml",
		"search-tool.yml", "update-schedule.sh"} {
		copyFile(s.kit, kit, name)
	}
	put(t, home, "h-manifest.conf", "DENDRA_REF=v1.2.3\n")
	put(t, lib, "install.sh", "exit 9\n")
	put(t, kit, "kit_update.sh", "[ \"$1\" = --check-cards ] || exit 9\n")
	s.tool("git", "#!/bin/sh\necho v1.2.3\n")
	s.tool("nvidia-smi", "#!/bin/sh\nexit 1\n")
	put(t, s.root, ".env", searchSettings+"DENDRA_SLOT_CARDS=GPU-a,GPU-b\nDENDRA_GPU_UUID=GPU-a\n")
	put(t, s.root, "gpu/1/.card-slot-paused", "GPU-b\n")
	put(t, s.root, "engine", kitDocker)
	s.tool("docker", `#!/bin/sh
case "$*" in
	"ps -a --filter label=com.docker.compose.project "*)
		echo dendra-miner-mainnet-g1
		exit 0 ;;
	"compose -p dendra-miner-mainnet-g1 start")
		echo paused >> "$FAKE/starts"
		exit 1 ;;
	"compose -p dendra-miner-mainnet start")
		cat "$FAKE/up" > "$FAKE/stale"
		echo start >> "$FAKE/starts"
		exit 0 ;;
	"ps -a "*"project=dendra-miner-mainnet"*)
		printf '%s\n' miner searcher search-door search-tool
		exit 0 ;;
	"compose -p dendra-miner-mainnet logs "*)
		echo "$*" > "$FAKE/logs"
		exit 0 ;;
esac
exec bash "$FAKE/engine" "$@"
`)
	const wallet = "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0"
	put(t, home, "applied", "v1.2.3|auto|0|"+wallet+"||unread\n")
	put(t, s.root, "web-search", "choice=off\nmachines=7\n")
	put(t, s.root, "web-search.flight-sheet", "1|7\n")
	put(t, s.root, "up", allSearch)
	restart := func(sheet string) {
		t.Helper()
		env := []string{"HOME=" + home, "DENDRA_DIR=" + home, "DENDRA_HIVE_STATE=" + home, "XDG_CONFIG_HOME=" + home,
			"CUSTOM_TEMPLATE=" + wallet, "CUSTOM_USER_CONFIG=YES=1\n" + sheet}
		s.run(0, env, filepath.Join(home, "h-config.sh"))
		// When the Docker log stream ends, the runner requests a HiveOS restart.
		s.run(1, env, filepath.Join(home, "h-run.sh"))
		logs := s.read("logs")
		if s.read("stale") != "" || strings.Contains(logs, "search") || !strings.HasSuffix(logs, " miner\n") {
			t.Fatal("resuming the miner included stale search containers or their logs")
		}
	}
	restart("SEARCH=1\nSEARCH_MACHINES=7")
	if s.read("up") != "" || s.read("web-search") != "choice=off\nmachines=7\n" {
		t.Fatal("an unchanged flight sheet undid the local stop after a power cut")
	}
	restart("SEARCH=0\nSEARCH_MACHINES=bad")
	if s.read("web-search.flight-sheet") != "0|7\n" || s.read("web-search.refused") == "" {
		t.Fatal("the invalid count hid the stop or lost the last valid count")
	}
	restart("SEARCH=1\nSEARCH_MACHINES=7")
	if s.read("starts") != "start\nstart\nstart\n" || s.read("up") != allSearch {
		t.Fatal("the corrected flight sheet did not resume the miner and its search")
	}
}
