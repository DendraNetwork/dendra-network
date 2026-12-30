package presence

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// A missing kit version counts as zero. Check the installed CLI before sending the field.

var commitHelp = func(args ...string) Answer {
	out, stderr, err := chaincli.Command("", args...)
	return Answer{Out: out, Err: stderr, Ran: err == nil}
}

// Share CLI support and chain version checks across all commitments in the process.
var commitKit struct {
	sync.Mutex
	cli KitCLI
	// jobs is the jobs module's version last read on the chain, at jobsAt (zero: never asked); jobsRead tells
	// whether the last asking, at jobsAt, read a version.
	jobs                uint64
	jobsAt, confirmedAt time.Time
	jobsRead            bool
	jobsWait            time.Duration
	cache               EpochCache
	log                 func(string)
}

// CommitKitJobsVersion is the first jobs version that reads the kit number.
const CommitKitJobsVersion = 3

// Use the same chain selection as other commands in this process.
var (
	commitChain = func(args ...string) Answer {
		i := len(args)
		for n, a := range args {
			if a == "--" {
				i = n
				break
			}
		}
		node := (&chaincli.Chain{Node: os.Getenv(config.NodeEnv)}).NodeFlags()
		all := append(append(append([]string{}, args[:i]...), node...), args[i:]...)
		out, stderr, err := chaincli.Command("", all...)
		return Answer{Out: out, Err: stderr, Ran: err == nil}
	}
	commitNow = time.Now
)

// RestoreCommitEpoch is called before the daemon starts its workers. The saved version
// can confirm that a field is supported, while a version below its threshold still needs a fresh read.
func RestoreCommitEpoch(stateDir, chainID string, log func(string)) {
	commitKit.Lock()
	defer commitKit.Unlock()
	commitKit.cache = EpochCache{Path: filepath.Join(stateDir, "jobs-version.json"), ChainID: chainID}
	commitKit.log = log
	commitKit.jobs, commitKit.confirmedAt = commitKit.cache.Read(commitNow())
}

// CommitConfigJobsVersion is the first jobs version that reads the configuration hash.
const CommitConfigJobsVersion = 4

// Share a version reading across commit flags. Retry older versions and back off on read failures.
func commitEpochAllows(from uint64) bool {
	now := commitNow()
	if !EpochFresh(commitKit.confirmedAt, now) {
		commitKit.jobs, commitKit.jobsRead = 0, false
	}
	if commitKit.jobs >= from {
		return true
	}
	if !commitKit.jobsAt.IsZero() && !now.Before(commitKit.jobsAt) && now.Sub(commitKit.jobsAt) < max(EpochRetryEvery, commitKit.jobsWait) {
		return false
	}
	v, ok, _ := readJobsVersion(commitChain)
	commitKit.jobsAt = commitNow()
	commitKit.jobsRead = ok
	if !ok {
		commitKit.jobsWait = min(max(EpochRetryEvery, 2*commitKit.jobsWait), EpochProbeEvery)
		return false
	}
	commitKit.jobsWait = 0
	commitKit.jobs, commitKit.confirmedAt = v, commitKit.jobsAt
	if err := commitKit.cache.Write(v, commitKit.confirmedAt); err != nil && commitKit.log != nil {
		commitKit.log(fmt.Sprintf("[daemon] Could not save the jobs module version: %s", err))
	}
	return commitKit.jobs >= from
}

// A failed read cannot establish that the module predates a field.
func commitEpochReadBelow(from uint64) bool {
	return !commitEpochAllows(from) && commitKit.jobsRead
}

// CommitKitFlags includes a readable kit version only when supported.
func CommitKitFlags(kit *uint64) []string {
	flags, _ := CommitKitReading(kit)
	return flags
}

// CommitKitReading tells the daemon whether an unread chain version should postpone a commit.
func CommitKitReading(kit *uint64) (flags []string, ready bool) {
	if kit == nil || *kit == 0 {
		return nil, true
	}
	commitKit.Lock()
	defer commitKit.Unlock()
	if commitKit.cli.Run == nil {
		commitKit.cli = KitCLI{Run: func(args ...string) Answer { return commitHelp(args...) }}
	}
	if commitKit.cli.Has([]string{"tx", "jobs"}, "create-commit", "--kit-version") != 1 {
		return nil, true
	}
	if !commitEpochAllows(CommitKitJobsVersion) {
		return nil, commitKit.jobsRead || commitKit.cache.Path == ""
	}
	return []string{"--kit-version", strconv.FormatUint(*kit, 10)}, true
}

// configHash is the form of a config_hash the chain compares (x/modelregistry/types/model.go::ComputeConfig.Digest,
// 64 lowercase hex digits), which is also the form of an answer_hash (x/jobs/types/answer_hash.go::IsAnswerHash).
var configHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CommitConfigFlags needs a valid hash and support from the chain and the installed CLI.
func CommitConfigFlags(hash string) []string {
	if !configHash.MatchString(hash) {
		return nil
	}
	commitKit.Lock()
	defer commitKit.Unlock()
	if commitKit.cli.Run == nil {
		commitKit.cli = KitCLI{Run: func(args ...string) Answer { return commitHelp(args...) }}
	}
	if commitKit.cli.Has([]string{"tx", "jobs"}, "create-commit", "--config-hash") != 1 || !commitEpochAllows(CommitConfigJobsVersion) {
		return nil
	}
	return []string{"--config-hash", hash}
}

// CommitAnswerJobsVersion is the first jobs version that reads the answer hash.
const CommitAnswerJobsVersion = 5

// CommitAnswerFlags requires support from both the chain and the CLI. The flag changes the result commitment.
func CommitAnswerFlags(hash string) []string {
	if !configHash.MatchString(hash) {
		return nil
	}
	commitKit.Lock()
	defer commitKit.Unlock()
	if commitKit.cli.Run == nil {
		commitKit.cli = KitCLI{Run: func(args ...string) Answer { return commitHelp(args...) }}
	}
	if commitKit.cli.Has([]string{"tx", "jobs"}, "create-commit", "--answer-hash") != 1 || !commitEpochAllows(CommitAnswerJobsVersion) {
		return nil
	}
	return []string{"--answer-hash", hash}
}

// CommitAnswerUnread prevents a judge from treating an unreadable answer hash as an absent one.
func CommitAnswerUnread() bool {
	commitKit.Lock()
	defer commitKit.Unlock()
	if commitKit.cli.Run == nil {
		commitKit.cli = KitCLI{Run: func(args ...string) Answer { return commitHelp(args...) }}
	}
	return !commitEpochReadBelow(CommitAnswerJobsVersion) && commitKit.cli.Has([]string{"tx", "jobs"}, "create-commit", "--answer-hash") != 1
}

// CommitAnswerReadBelow distinguishes a known older module from a failed version query.
func CommitAnswerReadBelow() bool {
	commitKit.Lock()
	defer commitKit.Unlock()
	return commitEpochReadBelow(CommitAnswerJobsVersion)
}
