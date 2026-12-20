package presence

import (
	"encoding/json"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// EpochCache records a successful reading for the chain named by the signed declaration.
type EpochCache struct {
	Path, ChainID string
}

// EpochFresh bounds the time a single RPC answer can authorize a field, including across restarts.
func EpochFresh(at, now time.Time) bool {
	return !at.IsZero() && !now.Before(at) && now.Sub(at) < time.Hour
}

type epochReading struct {
	ReadAt  time.Time `json:"read_at"`
	ChainID string    `json:"chain_id"`
	Version *uint64   `json:"version"`
}

func (c EpochCache) Read(now time.Time) (uint64, time.Time) {
	if c.Path == "" || c.ChainID == "" {
		return 0, time.Time{}
	}
	b, err := os.ReadFile(c.Path)
	var stored epochReading
	if err != nil || json.Unmarshal(b, &stored) != nil || stored.ChainID != c.ChainID || stored.Version == nil || !EpochFresh(stored.ReadAt, now) {
		return 0, time.Time{}
	}
	return *stored.Version, stored.ReadAt
}

func (c EpochCache) Write(version uint64, at time.Time) error {
	if c.Path == "" || c.ChainID == "" {
		return nil
	}
	b, err := json.Marshal(epochReading{at, c.ChainID, &version})
	if err != nil {
		return err
	}
	return wire.PrivateWrite(c.Path, b)
}
