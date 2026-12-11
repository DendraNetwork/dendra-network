package main

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// A card answers one question at a time, so several miners that share one card look like several cards until they are
// asked together. The generator counts a class by what it answers in time while many of its questions wait at once.
const (
	// answerInTime leaves a card of the slowest class the time of two answers.
	answerInTime = 3 * time.Minute
	// unanswered is how long a question without an answer counts as waiting: a miner that is off holds no card busy.
	unanswered = 10 * time.Minute
	// speedWindow is the past the measure reads.
	speedWindow = 24 * time.Hour
	// speedSettled is how long after a question its answer is sure to be indexed (follow, every 15 seconds).
	speedSettled = answerInTime + time.Minute
	// speedSamples and speedMiners are the least that says anything: below either, the class keeps its count.
	speedSamples = 5
	speedMiners  = 4
	// A slowed class is asked together again for speedTrial at the start of every speedTrialEvery, so cards that
	// really are there earn their place back.
	speedTrialEvery = 8 * time.Hour
	speedTrial      = 10 * time.Minute
)

// asked is one question a miner was drawn for. A zero Answered means no answer reached the chain.
type asked struct {
	Class          string
	Sent, Answered time.Time
}

// underLoad is one question with the number of others its class was still answering when it was sent.
type underLoad struct {
	Waiting int
	InTime  bool
}

// measureSpeed reads questions ordered by the time they were sent.
func measureSpeed(questions []asked, now time.Time) map[string][]underLoad {
	out := map[string][]underLoad{}
	earlier := map[string][]asked{}
	for _, q := range questions {
		if now.Sub(q.Sent) >= speedSettled {
			u := underLoad{InTime: !q.Answered.IsZero() && q.Answered.Sub(q.Sent) <= answerInTime}
			for _, e := range earlier[q.Class] {
				if e.Answered.IsZero() && q.Sent.Sub(e.Sent) < unanswered || e.Answered.After(q.Sent) {
					u.Waiting++
				}
			}
			out[q.Class] = append(out[q.Class], u)
		}
		earlier[q.Class] = append(earlier[q.Class], q)
	}
	return out
}

// countBySpeed lowers the count of a class that answers less than half of its questions in time when at least half as
// many as its miners wait together. The same rule holds for every class, and a class without a measure keeps its count.
func countBySpeed(weights map[string]int, speed map[string][]underLoad, now time.Time) map[string]int {
	out := maps.Clone(weights)
	trial := now.UTC().Sub(now.UTC().Truncate(24*time.Hour))%speedTrialEvery < speedTrial
	for class, miners := range weights {
		loaded, inTime := 0, 0
		for _, u := range speed[class] {
			if 2*u.Waiting >= miners {
				loaded++
				if u.InTime {
					inTime++
				}
			}
		}
		if miners < speedMiners || loaded < speedSamples || 2*inTime >= loaded {
			continue
		}
		count := max(1, int(math.Round(float64(miners*inTime)/float64(loaded))))
		if trial {
			// Half the miners as a count lets as many questions wait as the class has miners (choose).
			count = max(count, (miners+1)/2)
		}
		out[class] = count
	}
	return out
}

func readSpeed(ctx context.Context, db *sql.DB, scope telemetry.Scope, now time.Time) (map[string][]underLoad, error) {
	rows, err := db.QueryContext(ctx, `select body->>'class', sent_at, (observed_stages->'commit'->>'time')::timestamptz
   from telemetry_workload_jobs where network=$1 and genesis=$2 and sent_at > $3 and coalesce(body->>'miner_id','') <> '' order by sent_at`,
		scope.Network, scope.Genesis, now.Add(-speedWindow))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var questions []asked
	for rows.Next() {
		var q asked
		var answered sql.NullTime
		if err := rows.Scan(&q.Class, &q.Sent, &answered); err != nil {
			return nil, err
		}
		q.Answered = answered.Time
		questions = append(questions, q)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return measureSpeed(questions, now), nil
}

// refreshSpeed keeps the last measure when the database cannot be read.
func (w *workload) refreshSpeed(db *sql.DB, scope telemetry.Scope) {
	ctx, done := context.WithTimeout(context.Background(), 20*time.Second)
	defer done()
	speed, err := readSpeed(ctx, db, scope, w.now())
	if err != nil {
		w.logf("answer speed will retry: %v", err)
		return
	}
	w.speed.Store(&speed)
}

func (w *workload) followSpeed(db *sql.DB, scope telemetry.Scope) {
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for range tick.C {
		w.refreshSpeed(db, scope)
	}
}

func (w *workload) realCounts(weights map[string]int) map[string]int {
	speed := w.speed.Load()
	if speed == nil {
		return weights
	}
	counts := countBySpeed(weights, *speed, w.now())
	if !maps.Equal(counts, w.lastCounts) {
		w.logf("miners counted per class: %v of %v online", counts, weights)
		w.lastCounts = counts
	}
	return counts
}
