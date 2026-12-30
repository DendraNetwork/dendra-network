package presence

import (
	"strconv"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// ReadPresenceWindow reads the height and the window length at that height for the relay warning.
func (p *Prover) ReadPresenceWindow() (height, blocks uint64) {
	st := p.read("status")
	if !st.OK() {
		return 0, 0
	}
	h := heightOf(st.Out)
	if h == nil {
		return 0, 0
	}
	a := p.read("query", "jobs", "get-avail-challenge", "--output", "json", "--height", strconv.FormatInt(*h, 10))
	if !a.OK() {
		return 0, 0
	}
	d, err := wire.Parse([]byte(a.Out))
	if err != nil {
		return 0, 0
	}
	n, ok := wire.ZeroUint63(d, "avail_epoch_blocks")
	if !ok || n <= 0 {
		return 0, 0
	}
	return uint64(*h), uint64(n)
}

// ReportStoredProof restores the last accepted proof before the daemon starts polling the relay.
func (p *Prover) ReportStoredProof() {
	epoch, height := storedProof(p.record())
	p.reportProof(epoch, height)
}

func storedProof(rec map[string]any) (epoch, height uint64) {
	epochKey, heightKey := "last_proven_epoch", "last_proven_height"
	if rec["state"] == Proven {
		epochKey, heightKey = "epoch", "height"
	}
	epoch, ok := wire.UintValue(rec[epochKey])
	if !ok {
		return 0, 0
	}
	height, _ = wire.UintValue(rec[heightKey])
	return epoch, height
}

func (p *Prover) reportProof(epoch any, height uint64) {
	if n, ok := wire.UintValue(epoch); p.Accepted != nil && height > 0 && ok {
		p.Accepted(n, height)
	}
}
