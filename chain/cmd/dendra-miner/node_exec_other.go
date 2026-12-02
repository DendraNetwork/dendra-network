//go:build !unix

package main

import "errors"

// startNode has no exec outside a Unix system: the node's container is a Linux one.
var startNode = func(string, []string, []string) error {
	return errors.New("node-init --then-start runs on Linux only")
}
