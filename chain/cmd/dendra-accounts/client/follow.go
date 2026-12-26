package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// The audit jury can publish a verdict after payment. Scan each range once for
// all jobs, independently of admission. Advance the cursor only after every write.
func (w *workload) follow(db *sql.DB, scope telemetry.Scope, initial int64) {
	path := filepath.Join(w.cfg.dataDir, "observation-height.json")
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		ctx, done := context.WithTimeout(context.Background(), 12*time.Second)
		err := w.followRange(ctx, db, scope, path, initial)
		done()
		if err != nil {
			w.logf("private stage index will retry: %v", err)
		}
		<-tick.C
	}
}
func (w *workload) followRange(ctx context.Context, db *sql.DB, scope telemetry.Scope, path string, initial int64) error {
	after := initial - 1
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err = json.Unmarshal(raw, &after); err != nil || after < 0 {
			return errors.New("invalid observation cursor")
		}
	case os.IsNotExist(err):
		if initial < 1 {
			return errors.New("missing initial observation height")
		}
		if err := writeJSON(path, after); err != nil {
			return err
		}
	default:
		return err
	}
	var head struct {
		Block struct {
			Header struct {
				Height json.Number
				Chain  string `json:"chain_id"`
			}
		}
	}
	if err = w.getJSON(ctx, "/cosmos/base/tendermint/v1beta1/blocks/latest", &head); err != nil {
		return err
	}
	height, err := head.Block.Header.Height.Int64()
	if err != nil || height < after || head.Block.Header.Chain != scope.Network {
		return errors.New("invalid stage index head")
	}
	// The head is shown before its transactions are indexed: leave it to a later turn. A cursor may already be at the
	// head, so this comes after the check above.
	if height--; height <= after {
		return nil
	}
	end := after + min(height-after, 64)
	err = w.scanMessages(ctx, after+1, end, func(id, name string, r receipt) error {
		if len(id) != 33 || !strings.HasPrefix(id, "w") {
			return nil
		}
		h, e := r.Height.Int64()
		if e != nil || h <= after || h > end || r.Time.IsZero() {
			return fmt.Errorf("invalid %s receipt height or time", name)
		}
		value, e := json.Marshal(observedStage(r, h))
		if e != nil {
			return e
		}
		// Keep the first successful message per stage even when replaying a range.
		_, e = db.ExecContext(ctx, `update telemetry_workload_jobs set observed_stages=jsonb_set(observed_stages,ARRAY[$4::text],$5::jsonb)
   where network=$1 and genesis=$2 and job_id=$3 and ($7::text='' or body->>'miner_id' = $7) and (not observed_stages ? $4 or (observed_stages->$4->>'height')::bigint > $6)`, scope.Network, scope.Genesis, id, name, string(value), h, r.revealMiner)
		return e
	})
	if err != nil {
		return err
	}
	return writeJSON(path, end)
}
