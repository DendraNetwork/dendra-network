package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// mainnetTablePath is where the mainnet genesis table is read: DENDRA_MAINNET_TABLE when it is set, else
// ../../dendra/onchain-staging/mainnet-genesis-table.json. The public tree has no such directory, and there alone
// the calling test skips.
func mainnetTablePath(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("DENDRA_MAINNET_TABLE"); path != "" {
		return path
	}
	staging := filepath.Join("..", "..", "dendra", "onchain-staging")
	if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to read", staging)
	}
	return filepath.Join(staging, "mainnet-genesis-table.json")
}

// The block interval every compiled block count of the binary is converted at, chaintime.TargetBlockSeconds, is
// the one the mainnet table decides (`block_interval.seconds`), and so is the interval the unbonding rule converts
// the evidence block bound with. Two hand-written values of one interval drift apart without a test failing: the
// table's durations would read at one interval and the binary's at another, and a block count such as
// emission.DefaultEpochBlocks would no longer mean the year it is written as.
func TestTargetBlockSecondsIsTheTables(t *testing.T) {
	path := mainnetTablePath(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var tab struct {
		BlockInterval *struct {
			Seconds *uint64 `json:"seconds"`
		} `json:"block_interval"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	require.NotNil(t, tab.BlockInterval, "%s names no block_interval", path)
	require.NotNil(t, tab.BlockInterval.Seconds, "%s names no block_interval.seconds", path)
	table := *tab.BlockInterval.Seconds
	require.Positive(t, table, "block_interval.seconds of %s", path)
	require.Equal(t, table, chaintime.TargetBlockSeconds,
		"chaintime.TargetBlockSeconds is not block_interval.seconds of %s: every compiled block count would mean another duration than the table's", path)
	require.Equal(t, time.Duration(table)*time.Second, evidenceBlockInterval,
		"the unbonding rule converts the evidence block bound at another interval than the table's")
}
