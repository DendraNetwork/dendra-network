// Package websearch holds what the miner, the gateway and the juror must read the same way: a search query, the results a
// model was given, and the envelope that carries both with the answer. It fetches nothing and writes no log.
package websearch

const (
	MaxQueryRunes = 200
	MaxRounds     = 2
	MaxResults    = 5

	MaxTitleBytes   = 120
	MaxAddressBytes = 2000
	MaxViaBytes     = 32
	MaxAsked        = 2 // web engines in one round

	// Pages that a miner opened. Nothing writes one yet.
	MaxPages        = 5
	MaxPassages     = 4 // of one page
	MaxPassageBytes = 1000

	// One result as ToolMessage writes it. Five of them and the first line stay under MaxMessageBytes.
	MaxResultBytes  = 490
	MaxMessageBytes = 2500
	// MaxCallTokens is the room of the model's call for a search: the miner stops it there, and the gateway counts it in
	// what a question with a search can cost.
	MaxCallTokens = 160

	// Read from one result before cleaning, so that a very long one costs little.
	maxRawResult = 16 << 10
)
