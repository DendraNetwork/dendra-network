package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/fit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const tuningSocket = "tuning.sock"
const tuningReserve = fit.EmbedderMB + fit.LoadOverheadMB

type tuningCard struct {
	Fingerprint, Driver, Reason string
	Total, Free                 uint64
}

var tuningUUID = regexp.MustCompile("^GPU-[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$")
var tuningDriver = regexp.MustCompile("^[0-9]+([.][0-9]+)+$")

func parseTuningCard(row string) (tuningCard, error) {
	f := strings.Split(strings.TrimSpace(row), ",")
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	if len(f) != 10 || !tuningUUID.MatchString(f[0]) || !tuningDriver.MatchString(f[9]) {
		return tuningCard{}, fmt.Errorf("read %d fields, expected one identified card and its driver", len(f))
	}
	if f[3] != "Disabled" || f[4] != "Disabled" {
		return tuningCard{}, fmt.Errorf("display active and mode read %q and %q, both must be Disabled", f[3], f[4])
	}
	total, totalErr := strconv.ParseUint(f[1], 10, 24)
	free, freeErr := strconv.ParseUint(f[2], 10, 24)
	if totalErr != nil || freeErr != nil || free <= tuningReserve || free > total {
		return tuningCard{}, fmt.Errorf("read %q MiB free of %q, need more than %d MiB free after loading", f[2], f[1], tuningReserve)
	}
	var values [4]float64
	for i := range values {
		n, err := strconv.ParseFloat(f[5+i], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
			return tuningCard{}, fmt.Errorf("read %q, expected numeric GPU load, temperature and power", f[5+i])
		}
		values[i] = n
	}
	if values[0] > 10 || values[1] <= 0 || values[1] >= 80 || values[2] >= values[3]*0.9 {
		return tuningCard{}, fmt.Errorf("load %.1f%%, temperature %.1f C, power %.1f of %.1f W, need at most 10%% load, 0 to 80 C exclusive and under 90%% power", values[0], values[1], values[2], values[3])
	}
	return tuningCard{Fingerprint: hw.Fingerprint(f[0]), Driver: f[9], Total: total, Free: free}, nil
}

// The reader accepts no command or arguments. Each connection gets one fresh reading,
// with the same fingerprint as the inventory. No card identifier leaves the reader.
func serveTuningCard(path string, run hw.Run) (func(), error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			answerTuningCard(c, run)
		}
	}()
	return func() { _ = listener.Close() }, nil
}

func answerTuningCard(c net.Conn, run hw.Run) {
	rc, row, _, err := run([]string{"nvidia-smi", "--query-gpu=uuid,memory.total,memory.free,display_active,display_mode,utilization.gpu,temperature.gpu,power.draw,power.limit,driver_version", "--format=csv,noheader,nounits"}, 3*time.Second)
	card, why := parseTuningCard(row)
	if err != nil || rc != 0 {
		card = tuningCard{Reason: fmt.Sprintf("driver query returned %d (%v), expected a successful reading", rc, err)}
	} else if why != nil {
		card.Reason = why.Error()
	}
	_ = c.SetWriteDeadline(time.Now().Add(time.Second))
	_ = json.NewEncoder(c).Encode(card)
	_ = c.Close()
}

type cardDial func() (net.Conn, error)

func readTuningCard(dial cardDial, slot string) (tuningCard, error) {
	c, err := dial()
	if err != nil {
		return tuningCard{}, err
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
	var card tuningCard
	if err := json.NewDecoder(io.LimitReader(c, 2048)).Decode(&card); err != nil {
		return tuningCard{}, err
	}
	if card.Reason != "" {
		return tuningCard{}, errors.New(card.Reason)
	}
	if !wire.HashPattern.MatchString(card.Fingerprint) || (slot != "" && card.Fingerprint != hw.Fingerprint(slot)) || card.Driver == "" || card.Free <= tuningReserve || card.Total < card.Free {
		return tuningCard{}, errors.New("the device reading is incomplete or differs from the slot binding")
	}
	return card, nil
}
