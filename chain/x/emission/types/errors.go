package types

// DONTCOVER

import (
	"cosmossdk.io/errors"
)

// x/emission module sentinel errors
var (
	ErrInvalidSigner   = errors.Register(ModuleName, 1100, "expected gov account as only signer for proposal message")
	ErrValidatorGate   = errors.Register(ModuleName, 1101, "refused by the validator gate")
	ErrGovernanceGuard = errors.Register(ModuleName, 1102, "refused by the governance guard")
)
