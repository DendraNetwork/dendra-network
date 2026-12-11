package tune

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ProfileVersion is the format of a stored profile; a file of another format is not read.
const ProfileVersion = 1

// MaxAge is how long a measurement holds: past it the machine is measured again, whatever it looks like (a driver, a
// kernel or an engine build moves speed without moving anything the key names).
const MaxAge = 30 * 24 * time.Hour

// DriftPercent is how far below the measured speed the observed speed may fall before the profile is called stale:
// the usage of the machine changed (another program holds the card, the CPU is shared), and the tuned setting was
// measured on a different machine than the one that now serves.
const DriftPercent = 25

// Machine is what a measurement is valid for: the hardware, the engine and the model with its pinned context. A
// profile applies only to the machine whose Key it carries.
type Machine struct {
	Cores         int      // logical CPUs
	RAMMB         uint64   // physical memory
	Cards         []string // one "<fingerprint>:<total MB>" per card, any order
	Engine        string   // the engine's version, as it reports it
	Model         string   // the work model the profile is for
	ContextTokens int      // the context the registry pins for it (num_ctx)
}

// Key is the identity of the machine as a hash of its canonical form: the same machine gives the same key whatever
// the order its cards were read in, and a change of any field gives another.
func (m Machine) Key() string {
	cards := append([]string(nil), m.Cards...)
	sort.Strings(cards)
	canon := fmt.Sprintf("v%d|cores=%d|ram=%d|cards=%s|engine=%s|model=%s|ctx=%d", ProfileVersion, m.Cores, m.RAMMB,
		strings.Join(cards, ","), m.Engine, m.Model, m.ContextTokens)
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:])
}

// Profile is one measurement kept: the best setting found, with what it was measured against.
type Profile struct {
	Version       int      `json:"version"`
	Key           string   `json:"key"`
	Model         string   `json:"model"`
	ContextTokens int      `json:"context_tokens"`
	Settings      Settings `json:"settings"`
	// BaselineRate and TunedRate are tokens per second of the engine's own defaults and of Settings, on the bench.
	BaselineRate float64 `json:"baseline_tokens_per_s"`
	TunedRate    float64 `json:"tuned_tokens_per_s"`
	// WordsPerS is the speed of Settings in the unit of the hardware report's speed file (words of the answer per
	// second of generation), the one the miner observes while it serves: drift is read against it.
	WordsPerS float64 `json:"tuned_words_per_s"`
	// PeakMB is what the loaded model took with Settings, the figure held under the ceiling at the measurement.
	PeakMB     uint64 `json:"peak_mb"`
	MeasuredAt int64  `json:"measured_at"`
}

// NewProfile is the profile of an outcome on a machine, at the time given. An outcome that kept the engine's defaults
// gives a profile all the same: it records that the machine was measured and that nothing beat the defaults.
func NewProfile(m Machine, o Outcome, now time.Time) Profile {
	return Profile{Version: ProfileVersion, Key: m.Key(), Model: m.Model, ContextTokens: m.ContextTokens,
		Settings: o.Best, BaselineRate: o.BaselineRate, TunedRate: o.BestRate, WordsPerS: o.BestWordsPerS,
		PeakMB: o.PeakMB, MeasuredAt: now.Unix()}
}

// Check is what a miner applies of a profile on the machine it runs on, at the time given: the profile's settings, or
// the zero Settings with the reason the profile is not applied. The reason is empty when the settings are the
// profile's own.
func Check(p Profile, now Machine, at time.Time) (Settings, string) {
	switch {
	case p.Version != ProfileVersion:
		return Settings{}, fmt.Sprintf("the profile is of format %d, this kit reads %d", p.Version, ProfileVersion)
	case p.Settings.Validate() != nil:
		return Settings{}, "the profile holds a setting out of bounds: " + p.Settings.Validate().Error()
	case p.TunedRate <= 0 || p.BaselineRate <= 0 || math.IsNaN(p.TunedRate+p.BaselineRate) || math.IsInf(p.TunedRate+p.BaselineRate, 0):
		return Settings{}, "the profile holds no measured speed"
	case p.Key != now.Key():
		return Settings{}, "the machine, its engine, the model or its context is not the one measured: measure again"
	case at.Unix() < p.MeasuredAt:
		return Settings{}, "the profile is dated in the future: measure again"
	case at.Sub(time.Unix(p.MeasuredAt, 0)) > MaxAge:
		return Settings{}, fmt.Sprintf("the profile is older than %d days: measure again", int(MaxAge/(24*time.Hour)))
	}
	return p.Settings, ""
}

// Drifted reports whether the speed the miner observes while serving (words per second, the hardware report's speed
// file) fell more than DriftPercent below the profile's: the usage of the machine changed since the measurement. An
// observation of zero, or a profile with no speed to compare with, is no drift (nothing was observed).
func Drifted(p Profile, observedWordsPerS float64) bool {
	if observedWordsPerS <= 0 || p.WordsPerS <= 0 {
		return false
	}
	return observedWordsPerS*100 < p.WordsPerS*(100-DriftPercent)
}

// Store keeps profiles in a directory, one file per model.
type Store struct{ Dir string }

func (s Store) path(model string) string {
	sum := sha256.Sum256([]byte(model))
	return filepath.Join(s.Dir, "tuning-"+hex.EncodeToString(sum[:8])+".json")
}

// Save writes the profile whole, by a temporary file and a rename, readable by its owner only.
func (s Store) Save(p Profile) error {
	if p.Model == "" || p.Settings.Validate() != nil {
		return errors.New("a profile with no model or with a setting out of bounds is not kept")
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.Dir, ".tuning.*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Chmod(tmp, 0o600) != nil || os.Rename(tmp, s.path(p.Model)) != nil {
		_ = os.Remove(tmp)
		return errors.Join(werr, cerr, errors.New("the profile could not be written"))
	}
	return nil
}

// Load reads the profile of a model: ErrNoProfile when there is none, an error when the file is not exactly a
// profile (unknown key, trailing data, another model's).
func (s Store) Load(model string) (Profile, error) {
	b, err := os.ReadFile(s.path(model))
	if errors.Is(err, os.ErrNotExist) {
		return Profile{}, ErrNoProfile
	}
	if err != nil {
		return Profile{}, err
	}
	var p Profile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Profile{}, fmt.Errorf("the profile is not readable: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Profile{}, errors.New("the profile has data after its object")
	}
	if p.Model != model {
		return Profile{}, errors.New("the profile is for another model")
	}
	return p, nil
}
