package chaincli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// TxProcessError describes a failed transaction command. Its message is safe for a one-line log.
type TxProcessError struct {
	status, excerpt string
}

func (e *TxProcessError) Error() string {
	if e.excerpt == "" {
		return e.status
	}
	return e.status + ": " + e.excerpt
}

func txProcessError(err error, stderr string) *TxProcessError {
	var exit *exec.ExitError
	status := "could not run dendrad"
	switch {
	case errors.As(err, &exit):
		status = exit.Error()
	case errors.Is(err, context.DeadlineExceeded):
		status = "dendrad timed out"
	case errors.Is(err, exec.ErrWaitDelay):
		status = "dendrad output pipes did not close in time"
	case errors.Is(err, ErrOutputBound):
		status = ErrOutputBound.Error()
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		status = "dendrad executable not found"
	case errors.Is(err, os.ErrPermission):
		status = "permission denied running dendrad"
	case errors.Is(err, wire.ErrClearRemote):
		status = "dendrad node transport refused"
	}
	return &TxProcessError{status: status, excerpt: txStderrExcerpt(stderr)}
}

// Emit only known diagnostic phrases. Stderr can contain credentials, key material, or terminal
// controls in arbitrary formats, including in otherwise useful messages or JSON.
func txStderrExcerpt(stderr string) string {
	if strings.TrimSpace(stderr) == "" {
		return ""
	}
	lower := strings.ToLower(stderr)
	for _, phrase := range [...]string{
		"pthread_create failed: Resource temporarily unavailable",
		"pthread_create failed",
		"failed to create new OS thread",
		"out of memory",
		"re-adjudication window has not elapsed",
		"sealed audit jury is still voting",
		"sealed re-adjudication jury is still voting",
		"juries below the participation floor",
		"no open dispute for this job",
		"dispute already resolved",
		"key not found",
		"not a valid name or address",
		"incorrect passphrase",
		"too many failed passphrase attempts",
		"connection refused",
		"connection reset by peer",
		"no such host",
		"TLS handshake timeout",
		"certificate signed by unknown authority",
		"i/o timeout",
		"insufficient funds",
		"insufficient fee",
		"out of gas",
		"account sequence mismatch",
		"rpc error: code = Unavailable",
		"rpc error: code = DeadlineExceeded",
		"rpc error: code = Unauthenticated",
		"rpc error: code = PermissionDenied",
	} {
		if strings.Contains(lower, strings.ToLower(phrase)) {
			const maxExcerpt = 160
			return phrase[:min(len(phrase), maxExcerpt)]
		}
	}
	return "stderr details withheld"
}
