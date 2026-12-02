//go:build unix

package main

import "syscall"

// startNode replaces this process with the node (`dendrad start`), so that the node is the container's first process
// and receives its signals; a variable so that a bench can see what would start.
var startNode = func(bin string, argv, env []string) error { return syscall.Exec(bin, argv, env) }
