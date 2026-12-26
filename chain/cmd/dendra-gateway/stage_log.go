package main

import (
	"strconv"
	"strings"
	"time"
)

// The stages of one free question, in one log line: where the wait of its reader goes. The line
// holds the job id and the model, which the chain publishes, and durations. Never a text, an
// address or a key.

type stage int

const (
	stageSent      stage = iota // the opening was broadcast
	stageIncluded               // it is in a block
	stageCommittee              // the chain drew the miner
	stageDeposit                // the sealed question is at the relay
	stageAnswer                 // the answer was opened
	stageCommit                 // the miner's commit was seen on chain
	stageSettled                // the chain shows the job paid
	stageCount
)

var stageNames = [stageCount]string{"sent", "included", "committee", "deposit", "answer", "commit", "settled"}

// startStages starts the clock of one question; a meter without it (a private job) logs no line.
func (m *txMeter) startStages(model string) {
	m.mu.Lock()
	m.asked, m.model = time.Now(), model
	m.mu.Unlock()
}

// reached notes the first time the question gets to a stage.
func (m *txMeter) reached(s stage) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.asked.IsZero() && m.stages[s] == 0 {
		m.stages[s] = max(time.Since(m.asked), time.Nanosecond)
	}
}

// logStages prints the line, "-" for a stage never reached.
func (m *txMeter) logStages(logf func(string, ...any), jid string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.asked.IsZero() || jid == "" {
		return
	}
	var line strings.Builder
	for s, name := range stageNames {
		line.WriteString(" " + name + "=")
		if m.stages[s] == 0 {
			line.WriteString("-")
			continue
		}
		line.WriteString(strconv.FormatInt(m.stages[s].Milliseconds(), 10))
	}
	logf("stages job=%s model=%s ms:%s", jid, m.model, line.String())
}
