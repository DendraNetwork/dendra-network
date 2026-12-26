//go:build !unix

package searcher

import "errors"

// holdState cannot lock on this system, so the searcher does not start on it.
func holdState(string) (func(), error) {
	return nil, errors.New("the searcher needs a system with flock to hold its state folder")
}
