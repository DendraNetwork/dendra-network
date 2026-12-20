//go:build linux

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelFetchMissingImportContinuesToPinCheck(t *testing.T) {
	store := t.TempDir()
	mount := filepath.Join(store, "absent")
	t.Setenv("DENDRA_MODEL_IMPORT", mount)
	t.Setenv("DENDRA_MODEL_MIRRORS", "")
	t.Setenv("DENDRA_MODEL_SOURCE_TIMEOUT", "")
	var log bytes.Buffer
	got := runModelFetch(context.Background(), []string{store, "sample", "", "", ""}, mount, &log)
	if got != exitRefused || !strings.Contains(log.String(), "Reconnect it") ||
		!strings.Contains(log.String(), mount) || !strings.Contains(log.String(), "the signed kit has model index pin") {
		t.Fatalf("missing import stopped the pin check: exit=%d, %s", got, &log)
	}
}
