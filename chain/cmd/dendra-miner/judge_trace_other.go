//go:build !linux

package main

import "errors"

func judgeTraceAppend(string, object) error {
	return errors.New("safe trace opening is unavailable")
}
