package main

import "github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"

// The person who reads the words live also sees the search: the query when it leaves, then how many results the model reads.

// phase seals one step of the search.
type phase func(*live.Sealer) ([]byte, error)

func (l *liveAnswer) searching(query string) {
	l.step(func(s *live.Sealer) ([]byte, error) { return s.Searching(query) })
}

func (l *liveAnswer) reading(results int) {
	if results > 0 {
		l.step(func(s *live.Sealer) ([]byte, error) { return s.Reading(results) })
	}
}

func (l *liveAnswer) step(p phase) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.stopped {
		l.phases = append(l.phases, p)
		l.signal()
	}
}

// nextPhase seals the oldest step that waits.
func (l *liveAnswer) nextPhase(s *sending) ([]byte, error) {
	seal := l.phases[0]
	l.phases, s.phased, s.told = l.phases[1:], true, l.status
	return seal(s.run)
}
