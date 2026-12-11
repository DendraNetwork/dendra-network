package fit

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
)

var (
	// ErrRegistryUnread: the model registry could not be read whole (the node, the answer or a record). The
	// choice is not decided: no table, no older reading and no default stands in for it.
	ErrRegistryUnread = errors.New("the model registry could not be read")
	// ErrRegistryEmpty: the registry was read and holds no model this kit can pick. It is not a verdict on the
	// machine, which may be large enough for every model: it is a registry, or a kit, to look at.
	ErrRegistryEmpty = errors.New("the model registry holds no text model this kit can pick")
)

// Excluded is a record of the registry the catalog leaves out, and why.
type Excluded struct {
	ID  string
	Why string
	// Notable is true for a record that should have been a candidate and is not usable as it stands: a record
	// this kit cannot read, with no min_mem_mb, or whose compute configuration is invalid. The operator is
	// told of these. A judge, an embedder, a revoked or not yet active model left out is the normal case.
	Notable bool
}

// RegistryCatalog is the catalog of the chain's model registry (G8): the text models a miner can be set to now.
// Chain is the one the rest of the kit reads the registry through (models.ReadRegistry). Entries reads the
// registry each time it is called.
//
// A record is a candidate when it is a text model whose record this kit reads whole, active at the height of
// the reading, never revoked, not within models.SunsetMargin blocks of its sunset (the chain's declarable
// models, x/modelregistry/types/model.go::DeclarableAt, that are in force already), with a min_mem_mb above
// zero and, when it carries a compute configuration, one the chain accepts and the engine of this kit can run.
// A record without a min_mem_mb is left out with a reason and never read as a model that needs no memory.
//
// A record with no compute configuration follows the kit's serve gate: while the chain enforces its registry
// (models.ReadArmed, which reads an unreadable parameter as enforced) the gate has no config_hash to send for
// it and the kit would not serve it, so it is left out; while the chain does not enforce it, the record is a
// candidate that starts from the safe fallback.
type RegistryCatalog struct {
	Chain models.Chain
	left  []Excluded
}

// Entries reads the registry and lists the candidates, sorted by id. An unreadable registry is
// ErrRegistryUnread, a registry with no candidate ErrRegistryEmpty; never an empty list.
func (c *RegistryCatalog) Entries() ([]Entry, error) {
	c.left = nil
	reg, err := models.ReadRegistry(c.Chain)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRegistryUnread, err)
	}
	entries, left := FromRegistry(reg, models.ReadArmed(c.Chain))
	c.left = left
	if len(entries) == 0 {
		return nil, fmt.Errorf("%w (%d records read)", ErrRegistryEmpty, len(reg.Models))
	}
	return entries, nil
}

// Left is what the last Entries call left out, sorted by id.
func (c *RegistryCatalog) Left() []Excluded { return slices.Clone(c.left) }

// FromRegistry is the catalog of a registry already read, armed saying whether the chain enforces its model
// registry: its candidates and the records it leaves out, both sorted by id.
func FromRegistry(reg models.Registry, armed bool) ([]Entry, []Excluded) {
	var entries []Entry
	var left []Excluded
	for _, m := range reg.Models {
		e, out := candidate(reg, m, armed)
		if out != nil {
			left = append(left, *out)
			continue
		}
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b Entry) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(left, func(a, b Excluded) int { return cmp.Compare(a.ID, b.ID) })
	return entries, left
}

// candidate is the entry of one record, or why the record is left out. The order of the tests puts the
// ordinary reasons (a judge, a revoked model) before the ones that blame the record.
func candidate(reg models.Registry, m models.Model, armed bool) (Entry, *Excluded) {
	out := func(notable bool, format string, args ...any) (Entry, *Excluded) {
		return Entry{}, &Excluded{ID: m.ID, Why: fmt.Sprintf(format, args...), Notable: notable}
	}
	f, height := m.Fiche, reg.Height
	declarable, why := reg.Declarable(m.ID)
	switch {
	case f.Unreadable != "":
		return out(true, "its registry record is unreadable by this kit (%s): update the kit", f.Unreadable)
	case f.Kind == modelregistrytypes.ModelKind_MODEL_KIND_UNSPECIFIED:
		return out(true, "its registry record has no kind")
	case f.Kind != modelregistrytypes.ModelKind_MODEL_KIND_TEXT:
		return out(false, "not a text model (%s)", f.Kind)
	case !declarable:
		return out(false, "%s", why)
	case m.ActivateHeight < 1:
		return out(false, "not active: its record has no activation height")
	case m.ActivateHeight > height:
		return out(false, "not active yet: it activates at height %d", m.ActivateHeight)
	case f.MinMemMB == 0:
		return out(true, "its registry record has no min_mem_mb, and the kit does not guess a figure")
	}
	e := Entry{ID: m.ID, MinMemMB: f.MinMemMB, WeightsMB: payloadMB(f)}
	if !f.HasCompute() {
		if armed {
			return out(true, "its registry record has no compute configuration, and the chain enforces its model registry: the kit would not serve it")
		}
		return e, nil
	}
	if err := f.Compute.ValidateBasic(f.Engines); err != nil {
		return out(true, "its registry record holds an invalid compute configuration (%v)", err)
	}
	if f.Compute.Speculative {
		return out(true, "its registry record asks for speculative decoding, which Ollama, the engine of this kit, does not run")
	}
	e.Settings = &Settings{NumParallel: uint(f.Compute.ParallelSlots), ContextTokens: uint(f.Compute.ContextTokens)}
	e.KVCacheType = f.Compute.KvCacheType
	return e, nil
}

// payloadMB is the size of the files the engine loads for the record (its weights and adapter artifacts), in MB
// and rounded up; 0 when the record names none or a size is missing, which leaves the entry to its min_mem_mb.
// A sum that would wrap is no size: 0.
func payloadMB(f models.Fiche) uint64 {
	var total uint64
	for _, a := range f.Payload() {
		if a.SizeBytes == 0 || total+a.SizeBytes < total {
			return 0
		}
		total += a.SizeBytes
	}
	return (total + (1 << 20) - 1) >> 20
}
