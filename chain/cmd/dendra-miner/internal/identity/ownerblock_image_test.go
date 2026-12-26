package identity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The image binaries: docker/Dockerfile.miner-go copies dendrad and dendra-miner onto a distroless base, with
// no shell and no coreutils. The rehearsal of 25/11 followed the printed procedure on that image, and its
// step 1, `exec -T miner cat ...`, failed: exec: "cat": executable file not found in $PATH.
var imageBinary = regexp.MustCompile(`COPY --from=build (?:--chown=\S+ )?/out/bin/(\S+) /usr/local/bin/`)

func imageBinaries(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docker", "Dockerfile.miner-go"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range imageBinary.FindAllStringSubmatch(string(b), -1) {
		got[m[1]] = true
	}
	if !got["dendrad"] || !got["dendra-miner"] || strings.Contains(string(b), "busybox") {
		t.Fatalf("the image's binaries changed: %v", got)
	}
	return got
}

var execInMiner = regexp.MustCompile(`docker exec -i dendra-miner-mainnet-miner-1 (\S+)`)

// Every command the owner runs inside the miner's container names a binary the image carries, and the copy
// out of the keys volume needs none.
func TestOwnerBlockRunsOnlyWhatTheImageCarries(t *testing.T) {
	have := imageBinaries(t)
	t.Setenv("DENDRA_MINER_CONTAINER", "dendra-miner-mainnet-miner-1")
	p := OwnerPrepared{OK: true, AccountNumber: "12298626229663391879", Sequence: "0",
		Generate: []string{"dendrad", "tx", "jobs", "create-miner"}}
	for _, sub := range []string{"create-miner", "update-miner"} {
		block := OwnerBlock("/data/keys", sub, p, address, "dendra", sub+".json", "OWNER", []string{"--node", "tcp://n:26657"})
		execs := execInMiner.FindAllStringSubmatch(block, -1)
		if len(execs) == 0 {
			t.Fatalf("%s: no step runs in the container:\n%s", sub, block)
		}
		for _, m := range execs {
			if !have[m[1]] {
				t.Fatalf("%s: a step runs %q, which the image does not carry:\n%s", sub, m[1], block)
			}
		}
		want := "docker cp dendra-miner-mainnet-miner-1:/data/keys/" + OwnerTxFile[sub] + " " + sub + ".json"
		if !strings.Contains(block, want) {
			t.Fatalf("%s: the copy out is not %q:\n%s", sub, want, block)
		}
	}
}
