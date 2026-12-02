package app

import jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

// appTestAnswerHash is a well-formed answer hash for the app benches that anchor a primary commit (F15,
// x/jobs/keeper/msg_server_commit.go::commitAnswerHashAllowed): the chain checks its form, never its opening. It is
// a fixed value, so the benches that compare the state of two runs or of two nodes see the same bytes.
var appTestAnswerHash = jobstypes.AnswerHash("app-fixture-job", "app-fixture-miner", "", "app-fixture-salt", []byte("app fixture answer"))

// appAnswerHashFor is the answer hash a bench's commit under key carries, for the helpers that build commits of every
// genre: appTestAnswerHash on a primary key, none on any other (a verdict, a re-commit, an epoch marker), which the
// chain refuses to carry one.
func appAnswerHashFor(key string) string {
	if p, ok := jobstypes.ParseCommitKey(key); ok && p.Kind == jobstypes.CommitKeyPrimary {
		return appTestAnswerHash
	}
	return ""
}

// appEmbeddingHashOf is the result_commit a bench's primary commit carries for the embedding text it used to post
// (G154, x/jobs/types/commit_result.go::ValidateCommitResult): the embedding hash of that text under fixed parts, so
// equal texts give equal results and distinct texts distinct ones, as before. The chain checks the form, never the
// opening.
func appEmbeddingHashOf(embedding string) string {
	return jobstypes.EmbeddingHash("app-fixture-job", "app-fixture-miner", "", "app-fixture-salt", embedding)
}

// appResultFor is the result_commit of a bench's commit under key, for the helpers that build commits of every genre:
// appEmbeddingHashOf(result) on a primary key, result unchanged on any other.
func appResultFor(key, result string) string {
	if p, ok := jobstypes.ParseCommitKey(key); ok && p.Kind == jobstypes.CommitKeyPrimary {
		return appEmbeddingHashOf(result)
	}
	return result
}
