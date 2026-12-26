package telemetry

import (
	"encoding/json"
	"regexp"
	"slices"
	"time"
)

// KitUpdate is the report of a kit's own updates: what runs its daily visits, when the last one came, what it did and the
// release it aimed at. It holds words of the lists below, dates and a release number: no path, no name, no text of a log.
const KitUpdate Kind = "kit_update"

// UpdateOther stands for a word these lists do not name.
const UpdateOther = "other"

// UpdateOverdue is how long a kit may go without a visit before it is said to have none. A visit comes every day.
const UpdateOverdue = 48 * time.Hour

// UpdateMisses is how many visits in a row may end without an answer before the owner is told. The first ones come back
// within the hour, which a judge's seat or a connection that comes back can need.
const UpdateMisses = 4

// The words that deploy/mainnet-miner/update-schedule.sh and kit_update.sh write.
var (
	updateSchedules = []string{"cron", "systemd", "loop", "package", "none"}
	updateProofs    = []string{"ok", "waiting", "silent", "missing", "duplicate", "package", "unproved",
		"no_git", "no_ssh_keygen", "no_sha256sum", "no_flock", "no_timeout", "no_python3", "no_docker", "no_home",
		"no_docker_access", "no_clone_access", "no_origin", "no_nvidia_smi", "no_write"}
	updateResults = []string{"none", "current", "updated", "skipped", "checked", "waiting", "available", "failed", "refused", "unmeasured"}
	updateReasons = []string{"", "settings", "tools", "lock", "clone", "local_changes", "signers", "interrupted", "node", "epoch", "docker",
		"origin", "release", "cards", "judge", "judge_seat", "start", "rollback"}
	// A test visit goes as far as a real one can without a change, so it can stop at the same steps.
	updateFound  = slices.Concat(updateProofs, updateReasons[1:])
	updateTarget = regexp.MustCompile(`^v[0-9]{1,6}[.][0-9]{1,6}[.][0-9]{1,6}$`)
)

// UpdateVisits is the state of a kit's updates, as the kit leaves it in app-public/kit-update.json.
type UpdateVisits struct {
	Schedule string `json:"schedule"`         // the program that runs the visits
	Proof    string `json:"proof"`            // what the last test visit found
	Since    int64  `json:"since,omitempty"`  // when the visits were scheduled
	Visit    int64  `json:"visit,omitempty"`  // the last visit
	At       int64  `json:"at,omitempty"`     // when its result was written
	Result   string `json:"result"`           // what it did
	Reason   string `json:"reason,omitempty"` // the step that stopped it
	Target   string `json:"target,omitempty"` // the release it aimed at
	Misses   int64  `json:"misses,omitempty"` // the visits in a row that did not end well
}

func updateWord(list []string, word string) string {
	if slices.Contains(list, word) {
		return word
	}
	return UpdateOther
}

// ReadUpdateVisits reads the kit's record. A word this version does not know becomes UpdateOther, and a date or a release that
// cannot be one is left out. false: the text is no record.
func ReadUpdateVisits(raw []byte, now time.Time) (UpdateVisits, bool) {
	var v UpdateVisits
	if json.Unmarshal(raw, &v) != nil || v.Schedule == "" || v.Result == "" {
		return UpdateVisits{}, false
	}
	v.Schedule, v.Proof = updateWord(updateSchedules, v.Schedule), updateWord(updateFound, v.Proof)
	v.Result, v.Reason = updateWord(updateResults, v.Result), updateWord(updateReasons, v.Reason)
	for _, date := range []*int64{&v.Since, &v.Visit, &v.At} {
		if *date < 0 || *date > now.Add(ClockSkew).Unix() {
			*date = 0
		}
	}
	if !updateTarget.MatchString(v.Target) {
		v.Target = ""
	}
	v.Misses = max(0, min(v.Misses, 1<<20))
	return v, true
}

// Overdue: no visit has come for UpdateOverdue, counted from the time they were scheduled for a kit that never had one.
func (v UpdateVisits) Overdue(now time.Time) bool {
	return now.Sub(time.Unix(max(v.Visit, v.Since), 0)) > UpdateOverdue
}

// Failed: the last release tried here did not install, and the previous one is back.
func (v UpdateVisits) Failed() bool { return v.Result == "failed" || v.Result == "waiting" }

// Stuck: the visits come and none has ended well for a while.
func (v UpdateVisits) Stuck() bool {
	return (v.Result == "refused" || v.Result == "unmeasured") && v.Misses >= UpdateMisses
}

func (v UpdateVisits) valid(measured int64) bool {
	known := func(list []string, word string) bool { return word == UpdateOther || slices.Contains(list, word) }
	for _, date := range []int64{v.Since, v.Visit, v.At} {
		if date < 0 || date > measured+int64(ClockSkew/time.Second) {
			return false
		}
	}
	return known(updateSchedules, v.Schedule) && known(updateFound, v.Proof) && known(updateResults, v.Result) &&
		known(updateReasons, v.Reason) && (v.Target == "" || updateTarget.MatchString(v.Target)) && v.Misses >= 0 && v.Misses <= 1<<20
}
