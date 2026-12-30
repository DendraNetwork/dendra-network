package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestVotedKitRead(t *testing.T) {
	now := time.Now()
	params := wire.Object{"next_min_kit_version": "13", "next_min_kit_version_height": "100"}
	read := func(args ...string) (wire.Object, error) {
		if strings.Join(args, " ") != "query jobs params --height 99 --output json" {
			t.Fatalf("query was not pinned to the live block: %v", args)
		}
		return wire.Object{"params": params}, nil
	}
	block := wire.Object{"version": "13", "vote": readKitVote(99, read, now)}
	if text, needs, ok := kit.VoteNotice(block, now); !ok || needs || !strings.Contains(text, "1 block left") {
		t.Error("an up-to-date miner should see the vote without an alert", text)
	}
	if _, _, ok := kit.VoteNotice(block, now.Add(31*time.Minute)); ok {
		t.Error("a stale height gave a countdown")
	}
	delete(params, "next_min_kit_version_height")
	if readKitVote(99, read, now) != nil {
		t.Error("vote without an activation block")
	}
}

func TestVotedKitStatus(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state")
	for _, c := range []struct {
		height int
		want   string
	}{{99, "kit 13 at block 100"}, {100, "minimum kit 13 is in force"}, {0, "minimum kit is unknown"}} {
		now := time.Now()
		body := fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"kit":{"version":12,"vote":{"at":%d,"height":%d,"min_kit_version":0,"next_min_kit_version":13,"next_min_kit_version_height":100}}}}`, now.Format(time.RFC3339), now.Unix(), c.height)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		text := captureMinerStdout(t, statusCLI, []string{"--file", file})
		if !strings.Contains(text, c.want) || (c.height == 99 && !strings.Contains(text, "1 block left")) {
			t.Errorf("height %d: missing %q in %s", c.height, c.want, text)
		}
	}
}
