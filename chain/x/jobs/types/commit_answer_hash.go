package types

import (
	"errors"
	"fmt"
)

// ValidateCommitAnswerHash is the rule of `answer_hash` (F15, answer_hash.go::AnswerHash), decided by the genre of
// the commit key and by nothing else (ParseCommitKey; a commit's `kind` is the sender's label). It is the one rule
// of both paths that write a commit: keeper/msg_server_commit.go::CreateCommit (through commitAnswerHashAllowed)
// and the genesis import (through ValidateGenesisCommitAnswerHash).
//
// A primary commit carries it, in the one form IsAnswerHash accepts. Without it a juror cannot tell the answer
// revealed to it from the answer committed: the embedding in `result_commit` stays above the juror's identity cosine
// after a one-digit edit. An absent hash is a refusal, never a default, and no parameter waives the rule, since a
// vote that could would disarm a security criterion: it holds from the genesis.
//
// Any other genre (a verdict, a re-commit, a re-commit's verdict, an epoch marker, a key of no genre the chain
// serves, and any genre added later) carries none: nothing reads it there, and its bytes would stay for the life of
// the chain (`DeleteCommit` refuses). The chain checks the form only; the opening needs the salt and the revealed
// answer, which only a juror holds (`cmd/dendra-miner/judge.go::judgePrompt`).
func ValidateCommitAnswerHash(kind CommitKeyKind, answerHash string) error {
	if kind != CommitKeyPrimary {
		if answerHash != "" {
			return errors.New("answer_hash is carried by a primary commit <jobId>__<minerId> only: this commit key must leave it empty")
		}
		return nil
	}
	if answerHash == "" {
		return errors.New("answer_hash missing: a primary commit carries the hash of its answer (x/jobs/types/answer_hash.go::AnswerHash)")
	}
	if !IsAnswerHash(answerHash) {
		return fmt.Errorf("answer_hash malformed: exactly %d lowercase hex digits expected", AnswerHashLen)
	}
	return nil
}

// ValidateGenesisCommitAnswerHash applies ValidateCommitAnswerHash to a commit a genesis carries, under the key it is
// stored at (its JobId): a genesis writes the commits without the message path, so a primary commit it carries holds
// the hash of its answer too, and no other commit holds one. A key of no shape ParseCommitKey serves is of no genre,
// and carries none. Both readers of a genesis call it: GenesisState.Validate, and keeper/genesis.go::Keeper.InitGenesis,
// since InitChain runs the import without Validate.
func ValidateGenesisCommitAnswerHash(c Commit) error {
	kind := CommitKeyInvalid
	if p, ok := ParseCommitKey(c.JobId); ok {
		kind = p.Kind
	}
	if err := ValidateCommitAnswerHash(kind, c.AnswerHash); err != nil {
		return fmt.Errorf("commit %q: %w", c.JobId, err)
	}
	return nil
}
