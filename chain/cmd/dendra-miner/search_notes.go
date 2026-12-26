package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// What stays of a search when the work on a job begins again. A query that left the machine must be told, and one question
// is one search: neither may depend on an embedding that fails or on a program that is killed.
//
// The disk holds which job searched, for which account and when, noted before the query leaves, and never the query. The
// memory holds the answer and the texts, until the answer is in the journal.

const (
	searchesName = "searches.json"
	searchesHold = 2 * time.Hour    // longer than anyone waits for an answer
	answerHold   = time.Hour        // in memory
	searchRest   = 10 * time.Minute // after an engine that did not answer in its time, or lost two answers in a row
	unreadRest   = time.Hour        // after a file of the searches that cannot be read: their hour is over then
	lostInARow   = 2
)

type pastSearch struct {
	Job     string `json:"job"`
	Account string `json:"account"`
	At      int64  `json:"at"` // in seconds
}

func (p pastSearch) at() time.Time { return time.Unix(p.At, 0) }

// keptAnswer is an answer that is not in the journal yet, or the searches of a job whose answer failed.
type keptAnswer struct {
	at     time.Time
	prompt string // its digest
	rounds []websearch.Round

	answer        string // empty when it is still to be written
	out           []byte
	inTok, outTok int
}

// recall reads the searches made before this program began. A damaged file could hide a full hour, so nothing is searched
// until that hour is over.
func (s *webSearch) recall(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recalled {
		return
	}
	s.recalled = true
	raw, err := os.ReadFile(filepath.Join(dir, searchesName))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var past []pastSearch
	if err == nil {
		err = json.Unmarshal(raw, &past)
	}
	if err != nil {
		s.restUntil = s.now().Add(unreadRest)
		return
	}
	s.past = append(past, s.past...)
}

// searched says whether a job searched already.
func (s *webSearch) searched(job string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.past {
		if p.Job == job {
			return true
		}
	}
	return false
}

// note writes the searches, the one that take just counted among them. A search that cannot be noted must not be made.
func (s *webSearch) note(dir string) error {
	s.mu.Lock()
	raw, err := json.Marshal(s.past)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return privateWrite(filepath.Join(dir, searchesName), raw)
}

// keep holds what a job has so far, for the next try.
func (s *webSearch) keep(job string, k keptAnswer) {
	k.at, k.out = s.now(), bytes.Clone(k.out)
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, old := range s.kept {
		if k.at.Sub(old.at) >= answerHold {
			delete(s.kept, other)
		}
	}
	s.kept[job] = k
}

func (s *webSearch) keptFor(job, prompt string) (keptAnswer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.kept[job]
	k.out = bytes.Clone(k.out) // the caller clears it
	return k, ok && k.prompt == prompt && s.now().Sub(k.at) < answerHold
}

// forget drops what was kept for a job, once its answer is in the journal.
func (s *webSearch) forget(job string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kept, job)
}

func (s *webSearch) keeps() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.kept)
}

// lost counts an answer that the model could not write from the texts. The search rests after two in a row, or at once when
// the engine used up its time: the next questions would lose as much.
func (s *webSearch) lost(outOfTime bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostNow++; outOfTime || s.lostNow >= lostInARow {
		s.lostNow, s.restUntil = 0, s.now().Add(searchRest)
	}
}

func (s *webSearch) written() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lostNow = 0
}
