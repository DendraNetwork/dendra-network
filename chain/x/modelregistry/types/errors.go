package types

// DONTCOVER

import (
	"cosmossdk.io/errors"
)

// x/modelregistry module sentinel errors
var (
	ErrInvalidSigner = errors.Register(ModuleName, 1100, "expected gov account as only signer for proposal message")
	ErrInvalidModel  = errors.Register(ModuleName, 1101, "invalid model record")
	ErrModelExists   = errors.Register(ModuleName, 1102, "model id already registered")
	ErrUnknownModel  = errors.Register(ModuleName, 1103, "unknown model")
	ErrTooEarly      = errors.Register(ModuleName, 1104, "height before the required delay")
	ErrModelState    = errors.Register(ModuleName, 1105, "model state does not allow this change")
	ErrScheduleSlot  = errors.Register(ModuleName, 1106, "a model of this kind already activates at this height")
	ErrSameWeights   = errors.Register(ModuleName, 1107, "weights already carried by another model")
)
