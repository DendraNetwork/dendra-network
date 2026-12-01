package chaincli

// SealedMessages are the two messages of a sealed jury (consensus epoch 16, x/jobs/keeper/msg_server_verdict.go):
// a juror seals its verdict in the commit phase, then reveals it. They join the closed list a miner signs, and
// the protocol's own work, which the chain exempts from fees when the operator signs for its own miner
// (x/jobs/keeper/free_work.go::freeWorkMiner). They are added here, from a file of their own, so that the
// literal lists of chain.go stay as they are; nothing else may add to those lists.
var SealedMessages = []string{"seal-verdict", "reveal-verdict"}

func init() {
	for _, m := range SealedMessages {
		Messages[m] = true
		WorkMessages[m] = true
	}
}
