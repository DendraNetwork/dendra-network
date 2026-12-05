package telemetry

import (
	"slices"
	"sync"
	"time"
)

type sample struct {
	count  int64
	total  float64
	recent []float64
}

func (s *sample) add(v float64) {
	const kept = 4096
	at := int(s.count % kept)
	s.count++
	s.total += v
	if at == len(s.recent) {
		s.recent = append(s.recent, v)
	} else {
		s.recent[at] = v
	}
}

func (s sample) metrics(name string) []Metric {
	if s.count == 0 {
		return []Metric{Unavailable(name + "_mean"), Unavailable(name + "_p95")}
	}
	slices.Sort(s.recent)
	mean := Measured(name+"_mean", s.total/float64(s.count))
	p95 := Measured(name+"_p95", s.recent[(95*len(s.recent)+99)/100-1])
	mean.Samples, p95.Samples = s.count, int64(len(s.recent))
	return []Metric{mean, p95}
}

type Samples struct {
	rates                        map[string]modelRate
	mu                           sync.Mutex
	generation, embedding, audit sample
	tokens, tokenSamples         int64
	decodeSeconds                float64
	lastSuccess                  time.Time
}

func (s *Samples) Add(kind string, elapsed time.Duration, tokenCount int, decode time.Duration) {
	if s == nil || elapsed < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ms := float64(elapsed) / float64(time.Millisecond)
	switch kind {
	case "generation":
		s.generation.add(ms)
		if tokenCount > 0 && decode > 0 {
			s.tokens += int64(tokenCount)
			s.tokenSamples++
			s.decodeSeconds += decode.Seconds()
		}
	case "embedding":
		s.embedding.add(ms)
	case "audit":
		s.audit.add(ms)
	default:
		return
	}
	s.lastSuccess = time.Now()
}

func (s *Samples) LastSuccess() Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastSuccess.IsZero() {
		return Unavailable("last_success")
	}
	return Measured("last_success", float64(s.lastSuccess.Unix()))
}

func (s *Samples) Window() []Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	rate := Unavailable("tokens_per_second")
	if s.tokenSamples > 0 {
		rate = Measured("tokens_per_second", float64(s.tokens)/s.decodeSeconds)
		rate.Samples = s.tokenSamples
	}
	first := State("first_token", "not_applicable")
	out := append(s.generation.metrics("generation"), rate, first)
	out = append(out, s.embedding.metrics("embedding")...)
	out = append(out, s.audit.metrics("audit")...)
	last := Unavailable("last_success")
	if !s.lastSuccess.IsZero() {
		last = Measured("last_success", float64(s.lastSuccess.Unix()))
	}
	out = append(out, last)
	s.generation, s.embedding, s.audit = sample{}, sample{}, sample{}
	s.tokens, s.tokenSamples, s.decodeSeconds = 0, 0, 0
	return out
}

type modelRate struct {
	at   time.Time
	rate float64
}

// Keep the last actual decode for each resident model, independently of the five-minute windows.
func (s *Samples) NoteRate(model string, tokens uint64, elapsed time.Duration, now time.Time) {
	if s == nil || SafeLabel(model) == "" || tokens == 0 || tokens > 1<<31 || elapsed <= 0 || elapsed > 24*time.Hour {
		return
	}
	rate := float64(tokens) / elapsed.Seconds()
	if rate > 1<<40 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rates == nil {
		s.rates = map[string]modelRate{}
	}
	if _, exists := s.rates[model]; !exists && len(s.rates) >= 64 {
		oldest := ""
		for key, v := range s.rates {
			if oldest == "" || v.at.Before(s.rates[oldest].at) {
				oldest = key
			}
		}
		delete(s.rates, oldest)
	}
	s.rates[model] = modelRate{now, rate}
}

func (s *Samples) ResidentRates(names []string, now time.Time) map[string]float64 {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rates := map[string]float64{}
	for _, model := range names {
		r, ok := s.rates[model]
		if ok && !now.Before(r.at) && now.Sub(r.at) <= 6*time.Hour {
			rates[model] = r.rate
		}
	}
	return rates
}
