package chaincli

// SealedMessages lists the verdict operations eligible for the operator's work quota.
var SealedMessages = []string{"seal-verdict", "reveal-verdict"}

func init() {
	for _, m := range SealedMessages {
		Messages[m] = true
		WorkMessages[m] = true
	}
}
