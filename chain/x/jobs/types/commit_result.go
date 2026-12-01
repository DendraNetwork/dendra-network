package types

import (
	"errors"
	"fmt"
	"strings"
)

// RedoVerdictInvalid and RedoVerdictValid are the two votes a redo juror posts in the open, under
// `<jobId>__redo__verdict__<jurorId>`: the primary's answer judged invalid, or valid. The audit verdict in the open
// keeps its own reading ("0" is invalid, anything else valid; keeper/audit_round.go::forEachJuryVote).
const (
	RedoVerdictInvalid = "0"
	RedoVerdictValid   = "1"
)

// ValidateCommitResult is the rule of `result_commit` (G154), decided by the genre of the commit key and by nothing
// else (ParseCommitKey; a commit's `kind` is the sender's label). Like ValidateCommitAnswerHash, it is the one rule of
// both paths that write a commit: keeper/msg_server_commit.go::CreateCommit, and the genesis import
// (ValidateGenesisCommitResult, read by GenesisState.Validate and keeper/genesis.go::Keeper.InitGenesis).
//
//   - A primary commit carries the embedding hash of its answer (embedding_hash.go::EmbeddingHash), in the one form
//     IsAnswerHash accepts. The embedding it carried before is refused: in the state, the transaction and the events
//     it confirmed a guessed answer by its cosine, without the salt.
//   - A re-commit `<jobId>__redo__<jurorId>` is refused: it carried a re-executed embedding, as public as the
//     primary's, and no path reads it any more. A redo jury votes.
//   - A redo verdict `<jobId>__redo__verdict__<jurorId>` is exactly RedoVerdictInvalid or RedoVerdictValid: the
//     tally reads it as a vote, and any other byte would have to be given a meaning.
//   - An audit verdict, an epoch marker and a key of no genre keep their rule: the length bound of CreateCommit.
func ValidateCommitResult(kind CommitKeyKind, result string) error {
	switch kind {
	case CommitKeyPrimary:
		if !IsAnswerHash(result) {
			return fmt.Errorf("result_commit of a primary commit is the embedding hash of its answer (x/jobs/types/embedding_hash.go::EmbeddingHash): exactly %d lowercase hex digits, never the embedding", AnswerHashLen)
		}
	case CommitKeyRedo:
		return errors.New("a re-commit <jobId>__redo__<minerId> is retired: a redo jury votes, under <jobId>__redo__verdict__<minerId>")
	case CommitKeyRedoVerdict:
		if result != RedoVerdictInvalid && result != RedoVerdictValid {
			return fmt.Errorf("result_commit of a redo verdict is %q (invalid) or %q (valid)", RedoVerdictInvalid, RedoVerdictValid)
		}
	}
	return nil
}

// ValidateGenesisJobId applies to a job a genesis carries the id rule of keeper/msg_server_open_job.go::OpenJob:
// non-empty, no "__". The separator splits a commit key (ParseCommitKey), so the commits of a job whose id carries it
// are of no genre and would escape the result rule below (G154, consensus review). Read by GenesisState.Validate and
// keeper/genesis.go::Keeper.InitGenesis.
func ValidateGenesisJobId(j Job) error {
	if j.JobId == "" || strings.Contains(j.JobId, "__") {
		return fmt.Errorf("job %q: invalid jobId (must be non-empty and contain no '__')", j.JobId)
	}
	return nil
}

// ValidateGenesisCommitResult applies ValidateCommitResult to a commit a genesis carries, under the key it is stored
// at (its JobId), as ValidateGenesisCommitAnswerHash does for `answer_hash`: a genesis cannot hold a commit the
// message path refuses. A key of no shape ParseCommitKey serves is of no genre.
func ValidateGenesisCommitResult(c Commit) error {
	kind := CommitKeyInvalid
	if p, ok := ParseCommitKey(c.JobId); ok {
		kind = p.Kind
	}
	if err := ValidateCommitResult(kind, c.ResultCommit); err != nil {
		return fmt.Errorf("commit %q: %w", c.JobId, err)
	}
	return nil
}
