//go:build !(linux && amd64)

package podtool

import (
	"context"
	"errors"
	"io"
	"runtime"
)

func keepTool(context.Context, string, io.Writer) error {
	return errors.New("it runs on linux/amd64 only, and this is " + runtime.GOOS + "/" + runtime.GOARCH)
}
