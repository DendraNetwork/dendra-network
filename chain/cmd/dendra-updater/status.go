package main

// What the application shows: dendra-updater status --json, the record of the last pass with the switch
// read again from the kit's .env. The schema is fixed (schema: 1); a field is added, never renamed.
// Times are UTC only.

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

type candidateDoc struct {
	Tag        string    `json:"tag"`
	Urgent     bool      `json:"urgent"`
	Signatures []string  `json:"signatures"`
	ApplyAt    time.Time `json:"apply_at"`
	BlocksLeft int64     `json:"blocks_left"`
}

type currentDoc struct {
	Tag    string `json:"tag"`
	Commit string `json:"commit"`
	Kit    int64  `json:"kit_version"`
	Epoch  int64  `json:"consensus_epoch"`
}

type stagedDoc struct {
	Tag   string `json:"tag"`
	State string `json:"state"`
	Plans string `json:"plans"`
	Image string `json:"node_image"`
	Why   string `json:"why,omitempty"`
}

type statusDoc struct {
	Schema        int           `json:"schema"`
	At            time.Time     `json:"at"`
	Switch        string        `json:"switch"` // on | off
	State         string        `json:"state"`  // up_to_date | pending | applying | staged | refused | failed | unmeasured | off
	Code          int           `json:"code"`
	Key           string        `json:"key"`
	Why           string        `json:"why"`
	Current       *currentDoc   `json:"current"`
	SignerKeys    int           `json:"signer_keys"`
	SignersNeeded int           `json:"signers_needed"`
	Candidate     *candidateDoc `json:"candidate"`
	StagedNext    *candidateDoc `json:"staged_next"`
	Staged        *stagedDoc    `json:"staged"`
	RefusedHigher []refusedTag  `json:"refused_higher"`
	RevokedTags   []string      `json:"revoked_tags"`
	RevokedKeys   []string      `json:"revoked_keys"`
	LastUpdate    *updateRecord `json:"last_update"`
	NextCheck     *time.Time    `json:"next_check"`
	Models        any           `json:"models"` // reserved for the models part (G68)
}

func stateOf(o *outcome) string {
	switch o.Key {
	case "updated", "newest", "nothing-newer", "no-release":
		return "up_to_date"
	case "pending":
		return "pending"
	case "off":
		return "off"
	case "staged-epoch":
		return "staged"
	case "upgrade-in-progress":
		return "applying"
	}
	switch o.Code {
	case codeFailed:
		return "failed"
	case codeRefused:
		return "refused"
	case codeUnmeasured:
		return "unmeasured"
	}
	return "up_to_date"
}

// finish fills the record of the pass.
func (r *runner) finish(o *outcome) {
	d := r.doc
	d.Schema, d.At = 1, r.now().UTC()
	if d.Switch == "" {
		d.Switch = "on"
	}
	d.State, d.Code, d.Key, d.Why = stateOf(o), o.Code, o.Key, o.Why
	if r.head != "" {
		d.Current = &currentDoc{Tag: r.tagNow, Commit: r.head, Kit: r.kitNow, Epoch: r.epochNow}
	}
	if r.signers != nil {
		d.SignerKeys = r.signers.distinctSigners()
	}
	d.SignersNeeded = minSigners
	d.RefusedHigher = r.refused
	if r.stg.State == "ok" || r.stg.State == "incomplete" {
		d.Staged = &stagedDoc{Tag: r.stg.Tag, State: r.stg.State, Plans: r.stg.Plans.Plans, Image: r.stg.Image, Why: r.stg.Why}
	}
	rev := r.st.revocations()
	d.RevokedTags, d.RevokedKeys = sortedKeys(rev.Tags), sortedKeys(rev.Keys)
	if n := len(r.st.History); n > 0 {
		h := r.st.History[n-1]
		d.LastUpdate = &h
	}
	r.st.Status = d
}

// printStatusLines is the human reading of the record, the lines the application shows (UTC only).
func printStatusLines(w io.Writer, d *statusDoc) {
	if d == nil {
		fmt.Fprintln(w, "No pass has run yet.")
		return
	}
	cur := "an untagged tree"
	if d.Current != nil && d.Current.Tag != "" {
		cur = d.Current.Tag
	}
	switch {
	case d.Switch == "off":
		fmt.Fprintln(w, "Automatic update is off.")
	case d.State == "pending" && d.Candidate != nil && d.Candidate.Urgent:
		fmt.Fprintf(w, "Urgent release %s: applies within the hour (from %s UTC).\n", d.Candidate.Tag, d.Candidate.ApplyAt.Format("2006-01-02 15:04"))
	case d.State == "pending" && d.Candidate != nil:
		fmt.Fprintf(w, "%s verified (%d signatures): applies at %s UTC.\n", d.Candidate.Tag, len(d.Candidate.Signatures), d.Candidate.ApplyAt.Format("2006-01-02 15:04"))
	case d.State == "up_to_date":
		fmt.Fprintf(w, "Up to date: %s.\n", cur)
	case d.State == "failed":
		fmt.Fprintf(w, "The last update failed and was undone: %s\n", d.Why)
	case d.State == "unmeasured":
		fmt.Fprintf(w, "Not checked: %s\n", d.Why)
	case d.State == "refused":
		fmt.Fprintf(w, "No update applied: %s\n", d.Why)
	}
	if d.SignerKeys < d.SignersNeeded {
		fmt.Fprintf(w, "This kit's signers file names %d key(s): no release applies by itself until it names %d.\n", d.SignerKeys, d.SignersNeeded)
	}
	for i, t := range d.RefusedHigher {
		if i == 3 {
			fmt.Fprintf(w, "... and %d more refused tags.\n", len(d.RefusedHigher)-3)
			break
		}
		fmt.Fprintf(w, "A higher tag, %s, is refused: %s You stay on %s.\n", t.Tag, strings.TrimSuffix(t.Why, ".")+".", cur)
	}
	if d.Staged != nil {
		fmt.Fprintf(w, "%s changes the network rules: staged, applied when the chain halts for plan %s.\n", d.Staged.Tag, orNone(d.Staged.Plans))
	}
	for _, t := range d.RevokedTags {
		if d.Current != nil && d.Current.Tag == t {
			fmt.Fprintf(w, "This kit runs %s, which the project revoked: roll back by hand (dendra-updater rollback).\n", t)
		}
	}
	fmt.Fprintf(w, "Last pass: %s UTC.\n", d.At.Format("2006-01-02 15:04"))
}

func printStatusJSON(w io.Writer, d *statusDoc) error {
	if d == nil {
		d = &statusDoc{Schema: 1, State: "unmeasured", Why: "no pass has run yet", SignersNeeded: minSigners}
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}
