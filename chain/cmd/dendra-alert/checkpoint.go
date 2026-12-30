package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const setCheckpoint = "DENDRA_ALERT_CHECKPOINT"

// The local receipt pins the bytes and the expiry verified at publication.
// The public front cannot move the deadline by changing either file.
func (a *app) checkCheckpoint(ctx context.Context, r *checkResult) {
	var receipt struct {
		Point, Signature string
		Expires          time.Time
	}
	data, err := os.ReadFile(a.cfg.checkpoint)
	if err != nil || json.Unmarshal(data, &receipt) != nil || receipt.Expires.IsZero() {
		r.Err = fmt.Errorf("read %s (%v), expected a verified checkpoint expiry. Check the publication receipt", a.cfg.checkpoint, err)
		return
	}
	url := strings.TrimSuffix(a.cfg.frontURL, "/status") + "/snapshots/mainnet-checkpoint.conf"
	for _, file := range []struct{ path, digest string }{{url, receipt.Point}, {url + ".sig", receipt.Signature}} {
		b, e := a.getBody(ctx, file.path)
		got := fmt.Sprintf("%x", sha256.Sum256(b))
		if e != nil || got != file.digest {
			r.Err = fmt.Errorf("read %s at %s (%v), expected %s. Run dendra_host.sh checkpoint check", got, file.path, e, file.digest)
			return
		}
	}
	left := receipt.Expires.Sub(a.now())
	note := fmt.Sprintf("the checkpoint expires at %s (%.2f days remaining)", receipt.Expires.UTC().Format(time.RFC3339), left.Hours()/24)
	r.Note += ", " + note
	if left < 72*time.Hour {
		r.Findings = append(r.Findings, finding{Key: "checkpoint", Fingerprint: receipt.Point, Text: note + ". Expected at least three days. Prepare and sign a fresh point.", Read: "dendra_host.sh checkpoint check"})
	}
}
