//go:build !unix

package workloadbudget

import (
	"errors"
	"os"
)

func lockFile(string) (*os.File, error) {
	return nil, errors.New("a saved signer total needs a system with flock")
}
