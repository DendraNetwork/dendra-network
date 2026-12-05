package main

import (
	"testing"
	"time"
)

func TestWitnessRequestReadDeadline(t *testing.T) {
	server := witnessServer("", nil)
	if server.ReadTimeout <= 0 || server.ReadTimeout > 2*time.Second {
		t.Fatalf("request read deadline %v exceeds the two-second budget", server.ReadTimeout)
	}
}
