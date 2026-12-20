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

// The kit flag of a create-commit. The chain applies the kit floor to every commit (answers, verdicts,
// markers) at the height of the commit, and a commit without kit_version reads 0, below any floor above
// zero (x/jobs/keeper/msg_server_commit.go::CreateCommit, x/jobs/keeper/kit_floor.go::kitFloorAllows).
// The field came with epoch 16 (kit_version = 80 on MsgCreateCommit, x/jobs at consensus version 3), as
// the AutoCLI flag --kit-version of `tx jobs create-commit` (x/jobs/module/autocli.go); a node of an
// earlier epoch refuses a message that carries it. A kit's dendrad is the one of its network, so the flag
// is sent exactly when this dendrad lists it. It lives here beside the proof's kit flags (ProofKitFlags)
// and the help reader both use (KitCLI, Offers). The Python reference sends no kit_version on a commit.

// commitHelp runs this process's dendrad for its help; a test replaces it.
var commitHelp = func(args ...string) Answer {
	out, stderr, err := chaincli.Command("", args...)
	return Answer{Out: out, Err: stderr, Ran: err == nil}
}

// commitKit is the help of `tx jobs create-commit`, read once per process (a dendrad cannot change while
// the process runs) and shared by the daemon, the judge worker and the reveal worker; an unread help is
// asked again at the next commit.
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

// CommitKitJobsVersion is the jobs module's consensus version from which MsgCreateCommit carries kit_version:
// version 3, epoch 16 (x/jobs/module/module.go::ConsensusVersion). A chain below it refuses a commit that
// carries the field, whatever this kit's dendrad lists.
const CommitKitJobsVersion = 3

// commitChain queries the chain through this process's dendrad, at the node run declared (DENDRA_NODE, which
// run and the verbs a host reader execs set from the network file); commitNow is the clock of its rereading.
// Tests replace both.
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

// resetCommitKit forgets what was read, for the tests.
func resetCommitKit() {
	commitKit.Lock()
	defer commitKit.Unlock()
	commitKit.cli, commitKit.jobs, commitKit.jobsAt, commitKit.jobsRead = KitCLI{}, 0, time.Time{}, false
	commitKit.confirmedAt = time.Time{}
	commitKit.jobsWait, commitKit.cache, commitKit.log = 0, EpochCache{}, nil
}

// RestoreCommitEpoch is called before the daemon starts its workers. The saved version
// can confirm that a field is supported, while a version below its threshold still needs a fresh read.
func RestoreCommitEpoch(stateDir, chainID string, log func(string)) {
	commitKit.Lock()
	defer commitKit.Unlock()
	commitKit.cache = EpochCache{Path: filepath.Join(stateDir, "jobs-version.json"), ChainID: chainID}
	commitKit.log = log
	commitKit.jobs, commitKit.confirmedAt = commitKit.cache.Read(commitNow())
}

// CommitConfigJobsVersion is the jobs module's consensus version from which MsgCreateCommit carries config_hash
// (field 81, proto/dendra/jobs/v1/tx.proto): version 4 (x/jobs/module/module.go::ConsensusVersion), the epoch 16
// of a new genesis that carries G8. No chain deployed at 4 lacks field 81; a chain below 4 refuses a commit that
// carries the field (an unknown critical field), whatever this kit's dendrad lists.
const CommitConfigJobsVersion = 4

// commitEpochAllows answers whether the chain runs a jobs module at version from or above, the version from which
// a field of the commit is read; the caller holds commitKit. The kit flag and the config flag share one reading:
// a recent reading at or above from allows the field. A lower version is checked again
// after EpochRetryEvery. After a failed read the retry wait increases up to EpochProbeEvery.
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

// commitEpochReadBelow answers whether the chain's jobs module was read below version from at the last asking (made
// by commitEpochAllows, on its clock); the caller holds commitKit. Unlike !commitEpochAllows, an unread version is not
// below: for a juror, a chain whose version it could not read may carry the field.
func commitEpochReadBelow(from uint64) bool {
	return !commitEpochAllows(from) && commitKit.jobsRead
}

// CommitKitFlags are the kit flags of one create-commit: `--kit-version <kit>` when the kit number is read
// and above zero, this process's dendrad lists the flag on `tx jobs create-commit`, and the chain's jobs module
// reads it (CommitKitJobsVersion, G107), none otherwise. An unread kit is never sent as a number.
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

// CommitConfigFlags is the configuration flag of one create-commit: `--config-hash <hash>` when hash is a digest of
// a compute configuration, this process's dendrad lists the flag on `tx jobs create-commit` (the AutoCLI flag of
// MsgCreateCommit.config_hash, x/jobs/module/autocli.go) and the chain's jobs module reads it
// (CommitConfigJobsVersion), none otherwise. It reads the help and the chain's version CommitKitFlags reads; an
// empty or malformed hash reads nothing and sends nothing. The chain requires the field once the registry is
// enforced (x/jobs/keeper/job_models.go::commitModelAllowed).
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

// CommitAnswerJobsVersion is the jobs module's consensus version from which MsgCreateCommit carries answer_hash
// (field 90, proto/dendra/jobs/v1/tx.proto): version 5 (x/jobs/module/module.go::ConsensusVersion), the epoch 16 of a
// new genesis that carries F15. A chain at 4 is an epoch 16 chain from before F15: it refuses a commit that carries
// the field (an unknown critical field), whatever this kit's dendrad lists, and none of its commits carries one.
const CommitAnswerJobsVersion = 5

// CommitAnswerFlags is the answer flag of one primary commit: `--answer-hash <hash>` when hash has the form the chain
// requires on a primary commit (x/jobs/keeper/msg_server_commit.go::commitAnswerHashAllowed, 64 lowercase hex
// digits), this process's dendrad lists the flag on `tx jobs create-commit` (the AutoCLI flag of
// MsgCreateCommit.answer_hash) and the chain's jobs module reads it (CommitAnswerJobsVersion), none otherwise. It
// reads the help and the chain's version CommitKitFlags reads; an empty or malformed hash reads nothing and sends
// nothing, and the chain then refuses the primary commit rather than store an answer bound to nothing. G154 rides
// on the same version: a commit that carries the flag carries the hash of its embedding as result_commit, never the
// embedding (cmd/dendra-miner/crypto.go::miner.anchoredResult, x/jobs/types/commit_result.go::ValidateCommitResult).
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

// CommitAnswerUnread reports that this process cannot read answer_hash on a chain that may carry it: the chain's
// jobs module is not read below CommitAnswerJobsVersion (read at or above it, or not read at all: an unread version
// is never taken as the lower one, through the wait before the next asking too), and this process's dendrad does not
// list `--answer-hash` on `tx jobs create-commit` (a binary from before F15, whose commit query drops field 90 as an
// unknown field), or its help is unreadable. A juror that reads no answer_hash there cannot tell an absent hash from
// one its binary lost, and abstains (cmd/dendra-miner/judge.go::judgePrompt) instead of judging by the embedding
// alone. Only a chain read below the version keeps the path of before.
func CommitAnswerUnread() bool {
	commitKit.Lock()
	defer commitKit.Unlock()
	if commitKit.cli.Run == nil {
		commitKit.cli = KitCLI{Run: func(args ...string) Answer { return commitHelp(args...) }}
	}
	return !commitEpochReadBelow(CommitAnswerJobsVersion) && commitKit.cli.Has([]string{"tx", "jobs"}, "create-commit", "--answer-hash") != 1
}

// CommitAnswerReadBelow reports that the chain's jobs module was read below CommitAnswerJobsVersion at the last
// asking (on the clock of CommitAnswerFlags): a chain from before F15 and G154, whose primary commit carries the
// embedding itself. An unread version is not below: a primary commit that goes without --answer-hash on such a chain
// carries nothing, never the embedding (cmd/dendra-miner/crypto.go::miner.anchoredResult), since a chain at or above
// the version refuses the vector after every node on its path has seen it.
func CommitAnswerReadBelow() bool {
	commitKit.Lock()
	defer commitKit.Unlock()
	return commitEpochReadBelow(CommitAnswerJobsVersion)
}
