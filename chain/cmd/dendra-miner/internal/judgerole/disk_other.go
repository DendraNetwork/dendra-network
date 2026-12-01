//go:build !linux

package judgerole

import "errors"

var errNoStatfs = errors.New("not read outside Linux")

// statfsAvail is not read outside Linux, where the miner runs: unread, never 0.
func statfsAvail(string) (uint64, error) { return 0, errNoStatfs }
