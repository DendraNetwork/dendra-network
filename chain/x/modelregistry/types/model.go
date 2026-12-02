package types

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// Bounds of a model record. MaxModelIdLen is the single bound on a model id in the whole chain: x/jobs
// reads it for the ids carried by jobs and commits.
const (
	MaxModelIdLen      = 128
	MaxArtifacts       = 16
	MaxEngines         = 4
	MaxArtifactPathLen = 256
	MaxHfRepoLen       = 128
	MinHfRepoLen       = 3
	MaxLicenseLen      = 64
	MaxRevokeReasonLen = 256
)

// Bounds of a compute configuration (`ComputeConfig.ValidateBasic`): 1 to 64 parallel request slots, and a
// context of 1 token to one mebitoken.
const (
	MinParallelSlots = 1
	MaxParallelSlots = 64
	MinContextTokens = 1
	MaxContextTokens = 1 << 20
)

var (
	modelIdRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
	engineRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]{0,31}$`)
	formatRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,15}$`)
	kvCacheTypeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,15}$`)
	hfRepoRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256Re      = regexp.MustCompile(`^[0-9a-f]{64}$`) // a SHA-256 digest or a weights merkle root
	commitRe      = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ValidateModelId checks the syntax and the length of a model id.
func ValidateModelId(id string) error {
	if len(id) == 0 || len(id) > MaxModelIdLen {
		return fmt.Errorf("model id must be 1 to %d bytes, got %d", MaxModelIdLen, len(id))
	}
	if !modelIdRe.MatchString(id) {
		return fmt.Errorf("model id %q must match %s", id, modelIdRe.String())
	}
	return nil
}

// IsWorkKind reports whether jobs can be opened on a model of this kind.
func IsWorkKind(k ModelKind) bool {
	return k == ModelKind_MODEL_KIND_TEXT || k == ModelKind_MODEL_KIND_IMAGE
}

// IsScheduledKind reports whether the model in force of this kind is chosen by the registry's schedule
// (`keeper/is_active.go::CurrentOfKind`) and frozen on each job.
func IsScheduledKind(k ModelKind) bool {
	return k == ModelKind_MODEL_KIND_JUDGE || k == ModelKind_MODEL_KIND_EMBEDDING
}

// ValidateBasic checks every rule of a model record that does not depend on the rest of the registry
// or on the current height. Both write paths call it: `keeper/msg_server_model.go::RegisterModel` and
// `GenesisState.Validate`.
func (m Model) ValidateBasic() error {
	if err := ValidateModelId(m.Id); err != nil {
		return err
	}
	if _, known := ModelKind_name[int32(m.Kind)]; !known || m.Kind == ModelKind_MODEL_KIND_UNSPECIFIED {
		return fmt.Errorf("model %s: kind must be text, image, judge or embedding", m.Id)
	}
	if m.ParamCount == 0 {
		return fmt.Errorf("model %s: param_count must be > 0", m.Id)
	}
	if m.MinMemMb == 0 {
		return fmt.Errorf("model %s: min_mem_mb must be > 0", m.Id)
	}
	if err := m.validateArtifacts(); err != nil {
		return err
	}
	if m.Replaces != "" {
		if err := ValidateModelId(m.Replaces); err != nil {
			return fmt.Errorf("model %s: replaces: %w", m.Id, err)
		}
		if m.Replaces == m.Id {
			return fmt.Errorf("model %s: replaces itself", m.Id)
		}
	}
	if m.BaseModelId != "" {
		if err := ValidateModelId(m.BaseModelId); err != nil {
			return fmt.Errorf("model %s: base_model_id: %w", m.Id, err)
		}
		if m.BaseModelId == m.Id {
			return fmt.Errorf("model %s: base_model_id is itself", m.Id)
		}
	}
	if m.ActivateHeight < 1 {
		return fmt.Errorf("model %s: activate_height must be >= 1", m.Id)
	}
	if m.SunsetHeight < 0 || (m.SunsetHeight != 0 && m.SunsetHeight <= m.ActivateHeight) {
		return fmt.Errorf("model %s: sunset_height must be 0 or above activate_height", m.Id)
	}
	if m.RevokedHeight < 0 || m.RegisteredHeight < 0 {
		return fmt.Errorf("model %s: heights must not be negative", m.Id)
	}
	if len(m.Engines) == 0 || len(m.Engines) > MaxEngines {
		return fmt.Errorf("model %s: 1 to %d engines, got %d", m.Id, MaxEngines, len(m.Engines))
	}
	seenEngine := map[string]bool{}
	for _, e := range m.Engines {
		if !engineRe.MatchString(e) {
			return fmt.Errorf("model %s: engine %q must match %s", m.Id, e, engineRe.String())
		}
		if seenEngine[e] {
			return fmt.Errorf("model %s: duplicate engine %q", m.Id, e)
		}
		seenEngine[e] = true
	}
	if err := m.Compute.ValidateBasic(m.Engines); err != nil {
		return fmt.Errorf("model %s: %w", m.Id, err)
	}
	if err := ValidatePrices(m.Kind, m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr); err != nil {
		return fmt.Errorf("model %s: %w", m.Id, err)
	}
	if len(m.License) == 0 || len(m.License) > MaxLicenseLen || strings.TrimSpace(m.License) != m.License ||
		strings.ContainsAny(m.License, "\t\r\n") {
		return fmt.Errorf("model %s: license must be 1 to %d characters without surrounding blanks", m.Id, MaxLicenseLen)
	}
	return nil
}

// MaxPriceUdndr is the bound `ValidatePrices` holds each price of a work model to, in udndr: the total supply of the
// chain, 10 000 000 DNDR fixed at genesis (R129), the value of `supply.total_udndr` in the mainnet genesis table
// (dendra/onchain-staging/mainnet-genesis-table.json). No account can ever pay a price above it. The chain holds no
// other constant for the supply: app/modelregistry_price_cap_test.go::TestModelPriceCapIsTheTableSupply compares
// the two, so that a change of the supply in the table does not leave the bound behind.
const MaxPriceUdndr uint64 = 10_000_000_000_000

// ValidatePrices: a work model has each of its three prices above zero and at most MaxPriceUdndr, the total
// supply, and its price per million input tokens is at most its price per million output tokens; a judge or an
// embedder is never paid per job, so all three are zero. The prices the mainnet genesis carries are fixed further
// by the decision that set them (app/genesis_mainnet_models.go::decidedModelPrices).
func ValidatePrices(kind ModelKind, minJobFee, priceOutPerMtok, priceInPerMtok uint64) error {
	if IsWorkKind(kind) {
		if minJobFee == 0 || priceOutPerMtok == 0 || priceInPerMtok == 0 {
			return fmt.Errorf("a text or image model needs min_job_fee_udndr > 0, price_out_per_mtok_udndr > 0 and price_in_per_mtok_udndr > 0")
		}
		for _, p := range []struct {
			field string
			udndr uint64
		}{
			{"min_job_fee_udndr", minJobFee},
			{"price_out_per_mtok_udndr", priceOutPerMtok},
			{"price_in_per_mtok_udndr", priceInPerMtok},
		} {
			if p.udndr > MaxPriceUdndr {
				return fmt.Errorf("%s must not exceed the total supply of %d udndr: got %d", p.field, MaxPriceUdndr, p.udndr)
			}
		}
		if priceInPerMtok > priceOutPerMtok {
			return fmt.Errorf("price_in_per_mtok_udndr must not exceed price_out_per_mtok_udndr: %d > %d", priceInPerMtok, priceOutPerMtok)
		}
		return nil
	}
	if minJobFee != 0 || priceOutPerMtok != 0 || priceInPerMtok != 0 {
		return fmt.Errorf("a judge or embedding model carries no price")
	}
	return nil
}

func (m Model) validateArtifacts() error {
	if len(m.Artifacts) == 0 || len(m.Artifacts) > MaxArtifacts {
		return fmt.Errorf("model %s: 1 to %d artifacts, got %d", m.Id, MaxArtifacts, len(m.Artifacts))
	}
	paths := map[string]bool{}
	digests := map[string]bool{}
	roots := map[string]bool{}
	weights, adapters := 0, 0
	for _, a := range m.Artifacts {
		if err := a.ValidateBasic(); err != nil {
			return fmt.Errorf("model %s: %w", m.Id, err)
		}
		if paths[a.Path] {
			return fmt.Errorf("model %s: duplicate artifact path %q", m.Id, a.Path)
		}
		paths[a.Path] = true
		if digests[a.Sha256] {
			return fmt.Errorf("model %s: duplicate artifact sha256 %s", m.Id, a.Sha256)
		}
		digests[a.Sha256] = true
		// Two files with one root would be one content under two digests: the record is false.
		if a.MerkleRoot != "" {
			if roots[a.MerkleRoot] {
				return fmt.Errorf("model %s: duplicate artifact merkle_root %s", m.Id, a.MerkleRoot)
			}
			roots[a.MerkleRoot] = true
		}
		switch a.Role {
		case ArtifactRole_ARTIFACT_ROLE_WEIGHTS:
			weights++
		case ArtifactRole_ARTIFACT_ROLE_ADAPTER:
			adapters++
		}
	}
	if adapters > 0 && m.BaseModelId == "" {
		return fmt.Errorf("model %s: an adapter artifact needs base_model_id", m.Id)
	}
	if adapters == 0 && m.BaseModelId != "" {
		return fmt.Errorf("model %s: base_model_id is set without an adapter artifact", m.Id)
	}
	if weights == 0 && adapters == 0 {
		return fmt.Errorf("model %s: at least one weights or adapter artifact", m.Id)
	}
	return nil
}

// ValidateBasic checks one artifact.
func (a Artifact) ValidateBasic() error {
	if len(a.Path) == 0 || len(a.Path) > MaxArtifactPathLen || strings.HasPrefix(a.Path, "/") ||
		strings.ContainsAny(a.Path, "\\\x00\t\r\n") {
		return fmt.Errorf("artifact path %q must be a relative path of 1 to %d bytes", a.Path, MaxArtifactPathLen)
	}
	for _, part := range strings.Split(a.Path, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("artifact path %q has an empty, . or .. segment", a.Path)
		}
	}
	if !sha256Re.MatchString(a.Sha256) {
		return fmt.Errorf("artifact %s: sha256 must be 64 lowercase hex digits", a.Path)
	}
	if a.SizeBytes == 0 {
		return fmt.Errorf("artifact %s: size_bytes must be > 0", a.Path)
	}
	if len(a.HfRepo) < MinHfRepoLen || len(a.HfRepo) > MaxHfRepoLen || !hfRepoRe.MatchString(a.HfRepo) {
		return fmt.Errorf("artifact %s: hf_repo must be org/name, %d to %d bytes", a.Path, MinHfRepoLen, MaxHfRepoLen)
	}
	if !commitRe.MatchString(a.HfRevision) {
		return fmt.Errorf("artifact %s: hf_revision must be a 40-digit lowercase commit SHA, not a branch or a tag", a.Path)
	}
	if _, known := ArtifactRole_name[int32(a.Role)]; !known || a.Role == ArtifactRole_ARTIFACT_ROLE_UNSPECIFIED {
		return fmt.Errorf("artifact %s: role must be weights, adapter or aux", a.Path)
	}
	// The merkle root opens a chunk of the weights to a trace audit (`merkle.go::WeightsMerkleRoot`). Nothing
	// opens an aux file, so it carries none. The chain checks the form; the kit checks the value.
	if a.Role == ArtifactRole_ARTIFACT_ROLE_AUX {
		if a.MerkleRoot != "" {
			return fmt.Errorf("artifact %s: an aux artifact carries no merkle_root", a.Path)
		}
	} else if !sha256Re.MatchString(a.MerkleRoot) {
		return fmt.Errorf("artifact %s: merkle_root must be 64 lowercase hex digits on a weights or adapter artifact", a.Path)
	}
	if !formatRe.MatchString(a.Format) {
		return fmt.Errorf("artifact %s: format must match %s", a.Path, formatRe.String())
	}
	return nil
}

// ActiveAt reports whether the model is active at height h: activated, not past its sunset, not revoked.
func (m Model) ActiveAt(h int64) bool {
	if m.ActivateHeight < 1 || h < m.ActivateHeight {
		return false
	}
	if m.SunsetHeight != 0 && h >= m.SunsetHeight {
		return false
	}
	if m.RevokedHeight != 0 && h >= m.RevokedHeight {
		return false
	}
	return true
}

// UsableForJobAt reports whether a job anchored at `freeze` may be served on this model. A sunset never
// reaches a job opened before it, since the anchor stays before the sunset; a revocation reaches every
// job, in flight included.
func (m Model) UsableForJobAt(freeze int64) bool {
	return m.ActiveAt(freeze) && m.RevokedHeight == 0
}

// DeclarableAt reports whether a miner may list this model as served at height h: registered, not
// revoked, not past its sunset. A model announced and not active yet is declarable, so the kit can
// declare it while it preloads it.
func (m Model) DeclarableAt(h int64) bool {
	if m.RevokedHeight != 0 {
		return false
	}
	return m.SunsetHeight == 0 || h < m.SunsetHeight
}

// WeightsMatch reports whether `hash` is the sha256 of one of the model's weights or adapter artifacts.
// The comparison ignores case; an empty hash never matches.
func (m Model) WeightsMatch(hash string) bool {
	h := strings.ToLower(strings.TrimSpace(hash))
	if h == "" {
		return false
	}
	for _, a := range m.Artifacts {
		if a.Role != ArtifactRole_ARTIFACT_ROLE_WEIGHTS && a.Role != ArtifactRole_ARTIFACT_ROLE_ADAPTER {
			continue
		}
		if a.Sha256 == h {
			return true
		}
	}
	return false
}

// TotalSizeBytes is the sum of the artifact sizes; it saturates instead of wrapping.
func (m Model) TotalSizeBytes() uint64 {
	var total uint64
	for _, a := range m.Artifacts {
		if total+a.SizeBytes < total {
			return ^uint64(0)
		}
		total += a.SizeBytes
	}
	return total
}

// ValidateBasic checks a compute configuration against the engines of its model. Every field is bounded
// by an expression that excludes `=` and the line break, so the encoding of `Digest` is unambiguous.
func (c ComputeConfig) ValidateBasic(engines []string) error {
	if c.Engine == "" {
		return fmt.Errorf("compute configuration required (engine is empty)")
	}
	if !engineRe.MatchString(c.Engine) {
		return fmt.Errorf("compute: engine %q must match %s", c.Engine, engineRe.String())
	}
	listed := false
	for _, e := range engines {
		if e == c.Engine {
			listed = true
			break
		}
	}
	if !listed {
		return fmt.Errorf("compute: engine %q is not one of the model's engines", c.Engine)
	}
	if !kvCacheTypeRe.MatchString(c.KvCacheType) {
		return fmt.Errorf("compute: kv_cache_type %q must match %s", c.KvCacheType, kvCacheTypeRe.String())
	}
	if c.ParallelSlots < MinParallelSlots || c.ParallelSlots > MaxParallelSlots {
		return fmt.Errorf("compute: parallel_slots must be %d to %d, got %d", MinParallelSlots, MaxParallelSlots, c.ParallelSlots)
	}
	if c.ContextTokens < MinContextTokens || c.ContextTokens > MaxContextTokens {
		return fmt.Errorf("compute: context_tokens must be %d to %d, got %d", MinContextTokens, MaxContextTokens, c.ContextTokens)
	}
	return nil
}

// computeDigestVersion heads the canonical encoding of a compute configuration. A change of the
// encoding is a new version, never a silent change of what a digest means.
const computeDigestVersion = "dendra-compute-v1"

// Digest is the digest of the configuration a commit carries in `config_hash`: the SHA-256, in 64
// lowercase hex digits, of a canonical encoding with one line per field, in this order:
//
//	dendra-compute-v1\nengine=<engine>\nkv_cache_type=<type>\nspeculative=<0|1>\nparallel_slots=<n>\ncontext_tokens=<n>\n
//
// It is computed, never stored. It means something only for a configuration that passes ValidateBasic.
func (c ComputeConfig) Digest() string {
	speculative := 0
	if c.Speculative {
		speculative = 1
	}
	enc := fmt.Sprintf("%s\nengine=%s\nkv_cache_type=%s\nspeculative=%d\nparallel_slots=%d\ncontext_tokens=%d\n",
		computeDigestVersion, c.Engine, c.KvCacheType, speculative, c.ParallelSlots, c.ContextTokens)
	sum := sha256.Sum256([]byte(enc))
	return hex.EncodeToString(sum[:])
}

// PayloadMerkleRoots returns the merkle roots of the weights and adapter artifacts.
func (m Model) PayloadMerkleRoots() []string {
	var out []string
	for _, a := range m.Artifacts {
		if a.Role == ArtifactRole_ARTIFACT_ROLE_WEIGHTS || a.Role == ArtifactRole_ARTIFACT_ROLE_ADAPTER {
			out = append(out, a.MerkleRoot)
		}
	}
	return out
}

// PayloadDigests returns the sha256 of the weights and adapter artifacts.
func (m Model) PayloadDigests() []string {
	var out []string
	for _, a := range m.Artifacts {
		if a.Role == ArtifactRole_ARTIFACT_ROLE_WEIGHTS || a.Role == ArtifactRole_ARTIFACT_ROLE_ADAPTER {
			out = append(out, a.Sha256)
		}
	}
	return out
}
