package hostcmd

import (
	"os/exec"
	"strings"
	"testing"
)

func place(set map[string]string) Where { return From(func(key string) string { return set[key] }) }

func secondCard() map[string]string {
	return map[string]string{
		"DENDRA_MINER_CONTAINER": "dendra-miner-mainnet-g2-miner-1",
		"DENDRA_MINER_IMAGE":     "ghcr.io/dendranetwork/miner-go@sha256:aa",
		"DENDRA_MINER_NETWORK":   "container:dendra-miner-mainnet-g2-card-net-1",
		"DENDRA_TOOLS_IMAGE":     "ollama/ollama:0.34.4@sha256:bb",
		"DENDRA_KIT_DIR":         "/srv/miner/dendra-network-mainnet/deploy/mainnet-miner",
		"DENDRA_HOST_SETTINGS":   "/srv/miner/dendra-miner/dendra/gpu/2/dendra-miner.conf",
	}
}

func TestCommandsOfASecondCard(t *testing.T) {
	w := place(secondCard())
	kit := "bash /srv/miner/dendra-network-mainnet/deploy/mainnet-miner/"
	told := "-e DENDRA_MINER_CONTAINER=dendra-miner-mainnet-g2-miner-1 -e DENDRA_MINER_IMAGE=ghcr.io/dendranetwork/miner-go@sha256:aa " +
		"-e DENDRA_TOOLS_IMAGE=ollama/ollama:0.34.4@sha256:bb -e DENDRA_MINER_NETWORK=container:dendra-miner-mainnet-g2-card-net-1 " +
		"-e DENDRA_KIT_DIR=/srv/miner/dendra-network-mainnet/deploy/mainnet-miner -e DENDRA_HOST_SETTINGS=/srv/miner/dendra-miner/dendra/gpu/2/dendra-miner.conf "
	options := "$(sed -n -e s/.--stake-max.[a-z0-9]*// -e s/^DENDRA_INSTALL_ARGS=//p /srv/miner/dendra-miner/dendra/.env)"
	for got, want := range map[string]string{
		w.Miner("status --json"):           "docker exec dendra-miner-mainnet-g2-miner-1 dendra-miner status --json",
		w.Miner("wallet sign"):             "docker exec -it dendra-miner-mainnet-g2-miner-1 dendra-miner wallet sign",
		w.Dendrad("query jobs"):            "docker exec dendra-miner-mainnet-g2-miner-1 dendrad query jobs",
		w.Stopped("exit --yes"):            "docker run --rm " + told + "--volumes-from dendra-miner-mainnet-g2-miner-1 --network container:dendra-miner-mainnet-g2-card-net-1 ghcr.io/dendranetwork/miner-go@sha256:aa exit --yes",
		w.Feed("tx broadcast -", "s.json"): "docker exec -i dendra-miner-mainnet-g2-miner-1 dendrad tx broadcast - < s.json",
		w.CopyOut("/data/keys/a", "b"):     "docker cp dendra-miner-mainnet-g2-miner-1:/data/keys/a b",
		// The two tools below print no command of the kit, so they are told nothing.
		w.StoppedDendrad("keys list"): "docker run --rm -it --entrypoint dendrad --volumes-from dendra-miner-mainnet-g2-miner-1 --network container:dendra-miner-mainnet-g2-card-net-1 ghcr.io/dendranetwork/miner-go@sha256:aa keys list",
		w.Move("/a", "/b"):            "docker run --rm --user 65532:65532 --entrypoint mv --volumes-from dendra-miner-mainnet-g2-miner-1 --network container:dendra-miner-mainnet-g2-card-net-1 ollama/ollama:0.34.4@sha256:bb /a /b",
		w.Service("logs", "a", ""):    "docker logs dendra-miner-mainnet-g2-a-1",
		w.Compose("down"):             "docker compose -p dendra-miner-mainnet-g2 down",
		w.KeysVolume():                "dendra-mainnet-g2-miner-keys",
		// The kit is updated and installed from the folder of slot 0, whatever the card that speaks.
		w.Update("--plan"):              kit + "kit_update.sh --dir /srv/miner/dendra-miner --plan",
		w.Search("machines 5"):          kit + "control.sh --dir /srv/miner/dendra-miner search machines 5",
		w.Option("--stake-max", "7"):    "bash -c '" + kit + "install.sh " + options + " --stake-max 7'",
		w.Option("--no-auto-stake", ""): "bash -c '" + kit + "install.sh $(sed -n -e s/^DENDRA_INSTALL_ARGS=//p /srv/miner/dendra-miner/dendra/.env) --no-auto-stake'",
	} {
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

func TestCommandsOnWindowsStartInTheDistribution(t *testing.T) {
	set := secondCard()
	set["DENDRA_WSL_DISTRO"] = "Ubuntu-24.04"
	w := place(set)
	for _, command := range []string{w.Miner("status"), w.Dendrad("query jobs"), w.Stopped("exit --yes"), w.StoppedDendrad("keys list"),
		w.Signed("d.json"), w.Feed("tx broadcast -", "d.json"), w.CopyOut("/a", "b"), w.Move("/a", "/b"), w.Compose("down"), w.Service("stop", "miner", ""), w.Docker("ps"), w.Update(""), w.Search("off"), w.Reinstall("--yes"), w.Option("--wallet", "a"), w.Install("--help")} {
		if !strings.HasPrefix(command, "wsl.exe -d Ubuntu-24.04 --exec ") || strings.Contains(command, `"`) {
			t.Errorf("not a command of PowerShell and of the Linux shell alike: %s", command)
		}
	}
}

// Without the kit (a rented pod, a build on the PATH) the plain command is the one that runs.
func TestCommandsWithoutTheKit(t *testing.T) {
	w := place(nil)
	for got, want := range map[string]string{
		w.Miner("wallet sign"):        "dendra-miner wallet sign",
		w.Dendrad("query jobs"):       "dendrad query jobs",
		w.Stopped("exit --yes"):       "dendra-miner exit --yes",
		w.StoppedDendrad("keys list"): "dendrad keys list",
		w.Signed("d.json"):            "dendra-miner exit --yes --signed d.json",
		w.Move("/a", "/b"):            "mv /a /b",
		w.Feed("tx broadcast -", "d"): "dendrad tx broadcast - < d",
		w.CopyOut("/a", "b"):          "cp /a b",
		w.Update(""):                  "bash deploy/mainnet-miner/kit_update.sh",
		w.Search("off"):               "bash deploy/mainnet-miner/control.sh search off",
	} {
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

// A setting that is no plain name never reaches a command a person will paste.
func TestAnUnusualSettingIsLeftOut(t *testing.T) {
	for _, bad := range []string{"a b", "x;reboot", "$(id)", "`id`", "a'b", "-rf", "a\nb", "../x y", "/a b", "/a;b", "/a/$(id)", "/a'b"} {
		set := map[string]string{}
		for key := range secondCard() {
			set[key] = bad
		}
		set["DENDRA_WSL_DISTRO"] = bad
		if w := place(set); w != (Where{}) {
			t.Errorf("%q is kept: %+v", bad, w)
		}
	}
}

func TestSentencesPutTheCommandBetweenBackquotes(t *testing.T) {
	for key, v := range secondCard() {
		t.Setenv(key, v)
	}
	if got, want := Miner("status"), "`docker exec dendra-miner-mainnet-g2-miner-1 dendra-miner status`"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// The shell must read back each value as it was given: a character with a meaning of its own, left bare, would cut the
// command or start another one.
func TestWordsComeBackWholeFromAShell(t *testing.T) {
	values := []string{"tcp://node:26657", "a b", "caf\u00e9"}
	for c := byte(' '); c < 0x7f; c++ {
		values = append(values, "x"+string(rune(c))+"y", string(rune(c))+"z")
	}
	out, err := exec.Command("sh", "-c", `printf '%s\n' `+Words(values)).Output()
	if err != nil {
		t.Fatalf("the shell refused the words: %v", err)
	}
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(got) != len(values) {
		t.Fatalf("%d values given, %d read back", len(values), len(got))
	}
	for i, want := range values {
		if got[i] != want {
			t.Errorf("value %q read back as %q", want, got[i])
		}
	}
}
