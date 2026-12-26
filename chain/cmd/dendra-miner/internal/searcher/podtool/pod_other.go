//go:build !linux

package podtool

import (
	"context"
	"errors"
	"io"
	"runtime"
)

var errMachine = errors.New("it runs on linux only, and this is " + runtime.GOOS)

func become(string) error { return errMachine }

func keepPod(context.Context, podOptions, io.Writer) error { return errMachine }
