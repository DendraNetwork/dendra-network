package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func honestProof(jid string, key, promptNonce []byte) any {
	proof, err := seal.SealProof(jid, key, promptNonce, fakeSalt)
	if err != nil {
		return err.Error()
	}
	return proof.Field()
}

const (
	saysCompared    = "are those it committed to on chain. This does not say that they are right"
	saysNotCompared = "were not compared with its commitment: "
	saysOtherWords  = "is not the one it committed to on chain"
)

// The salt is a secret between the miner and the one who asked: the device writes it nowhere.
func (r *rig) keepsNoSalt(t *testing.T, out *outcome) {
	t.Helper()
	all := strings.Join(r.log, "\n")
	if out != nil {
		var said strings.Builder
		report(&said, out)
		all += said.String()
	}
	files := 0
	if err := filepath.WalkDir(r.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		all += string(raw)
		files++
		return err
	}); err != nil || files == 0 {
		t.Fatal(files, err)
	}
	if strings.Contains(all, fakeSalt) {
		t.Errorf("the salt is written or said")
	}
}

func TestAskComparesTheAnswerWithItsCommitment(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.proof = honestProof })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !out.Settled || !strings.HasPrefix(out.Answer, "answer from ") {
		t.Fatalf("%+v, %v", out, err)
	}
	log := strings.Join(r.log, "\n")
	if strings.Count(log, saysCompared) != len(out.Verified) || strings.Contains(log, saysNotCompared) {
		t.Errorf("the device says:\n%s", log)
	}
	r.keepsNoSalt(t, out)
}

// warnsOfOtherWords checks that the reader of out is told that the answer is not the one committed to, and nothing better.
func (r *rig) warnsOfOtherWords(t *testing.T, out *outcome) {
	t.Helper()
	log := strings.Join(r.log, "\n")
	if !strings.Contains(log, saysOtherWords) || strings.Contains(log, saysCompared) || strings.Contains(log, saysNotCompared) {
		t.Errorf("the device says:\n%s", log)
	}
	if out == nil {
		return
	}
	var said strings.Builder
	report(&said, out)
	if !strings.Contains(said.String(), saysOtherWords) || strings.Contains(said.String(), "verified:") || len(out.Verified) != 0 {
		t.Errorf("verified %v, and the report is:\n%s", out.Verified, said.String())
	}
}

// The question is escrowed, and the chain keeps the escrow of a job whose miner committed: leaving the answer out would
// give the reader nothing for it.
func TestAskGivesAnAnswerThatItsMinerDidNotCommitTo(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.proof, f.answerMode = honestProof, "otherwords" })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !out.Settled || !strings.HasPrefix(out.Answer, "answer from ") {
		t.Fatalf("%+v, %v", out, err)
	}
	r.warnsOfOtherWords(t, out)
	r.keepsNoSalt(t, out)
}

// The same when the commitment comes after the wait, and settle recovers the answer.
func TestSettleGivesAnAnswerThatItsMinerDidNotCommitTo(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.proof, f.answerMode = honestProof, "nocommit" })
	o := fastOptions("q")
	o.CommitWait = 50 * time.Millisecond
	out, err := r.ask(t, o)
	escrowedButNotSettled(t, r, out, err)
	key := out.JobID + "__" + out.Committee[0]
	r.f.mu.Lock()
	r.f.commits[key] = fakeCommit{result: "rc", model: out.Model, answerHash: jobstypes.AnswerHash(out.JobID, out.Committee[0], "", fakeSalt, []byte("other words"))}
	r.f.mu.Unlock()
	var said strings.Builder
	if err := r.d.resumeSettlement(t.Context(), out.JobID, "", &said); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said.String(), "answer from ") || !strings.Contains(r.f.job(out.JobID).state, "paid") {
		t.Errorf("settle gives %q, and the job is %s", said.String(), r.f.job(out.JobID).state)
	}
	r.warnsOfOtherWords(t, nil)
	r.log = nil // the answer is on disk now, and is shown again
	if err := r.d.resumeSettlement(t.Context(), out.JobID, "", &said); err != nil || strings.Count(said.String(), "answer from ") != 2 {
		t.Errorf("settle again gives %q, %v", said.String(), err)
	}
	r.warnsOfOtherWords(t, nil)
}

// Of several answers, the one shown is not that of a miner known to have committed to other words, even when more sent it.
func TestTheAnswerOfAMinerThatCommittedToItGoesFirst(t *testing.T) {
	r := newRig(t, 10, nil)
	answer := func(text string) openedAnswer {
		return openedAnswer{text: text, bytes: []byte(text), salt: fakeSalt}
	}
	commit := func(miner, text string) {
		r.f.commits["job1__"+miner] = fakeCommit{result: "rc", answerHash: jobstypes.AnswerHash("job1", miner, "", fakeSalt, []byte(text))}
	}
	commit("a", "other")
	commit("b", "other")
	commit("c", "honest")
	members, o := []string{"a", "b", "c"}, fastOptions("q")
	answers := map[string]openedAnswer{"a": answer("false"), "b": answer("false"), "c": answer("honest")}
	v := r.d.verifyEngagement(t.Context(), "job1", &quote{}, members, answers, o)
	if v.answer != "honest" || strings.Join(v.verified(), ",") != "c" || len(v.members) != 3 {
		t.Errorf("%+v", v)
	}
	delete(answers, "c")
	if v = r.d.verifyEngagement(t.Context(), "job1", &quote{}, members, answers, o); v.answer != "false" || len(v.verified()) != 0 || len(v.members) != 2 {
		t.Errorf("%+v", v)
	}
}

// The commitment is to the bytes that were sealed, with their padding, and the reader is shown the text.
func TestAskComparesAPaddedAnswer(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.proof, f.answerMode = honestProof, "padded" })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !strings.HasPrefix(out.Answer, "answer from ") || strings.Contains(out.Answer, "\x00") {
		t.Fatalf("%+v, %v", out, err)
	}
	if log := strings.Join(r.log, "\n"); !strings.Contains(log, saysCompared) {
		t.Errorf("the device says:\n%s", log)
	}
}

// An answer whose words cannot be compared is given all the same, and never said to be compared.
func TestAskSaysWhenNothingWasCompared(t *testing.T) {
	for name, c := range map[string]struct {
		proof func(jid string, key, promptNonce []byte) any
		why   string
	}{
		"an older miner":         {nil, "the answer came without a proof"},
		"another job":            {func(jid string, key, n []byte) any { return honestProof(jid+"0", key, n) }, "the proof of the answer does not open"},
		"another question":       {func(jid string, key, n []byte) any { return honestProof(jid, key, make([]byte, 12)) }, "the proof of the answer does not open"},
		"another key":            {func(jid string, _, n []byte) any { return honestProof(jid, make([]byte, 32), n) }, "the proof of the answer does not open"},
		"nothing":                {func(string, []byte, []byte) any { return nil }, "the proof of the answer does not open"},
		"the salt, not sealed":   {func(string, []byte, []byte) any { return map[string]string{"salt": fakeSalt} }, "the proof of the answer does not open"},
		"a list instead of both": {func(string, []byte, []byte) any { return []int{1} }, "the proof of the answer does not open"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 10, func(f *fakeNet) { f.proof = c.proof })
			out, err := r.ask(t, fastOptions("q"))
			if err != nil || !out.Settled || out.Answer == "" {
				t.Fatalf("%+v, %v", out, err)
			}
			log := strings.Join(r.log, "\n")
			if strings.Count(log, saysNotCompared+c.why) != len(out.Verified) || strings.Contains(log, saysCompared) {
				t.Errorf("the device says:\n%s", log)
			}
			r.keepsNoSalt(t, out)
		})
	}
}

// A commitment without the hash of an answer leaves nothing to compare with.
func TestAskSaysWhenTheCommitmentHoldsNoHash(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.proof, f.answerMode = honestProof, "nohash" })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !out.Settled {
		t.Fatalf("%+v, %v", out, err)
	}
	if log := strings.Join(r.log, "\n"); !strings.Contains(log, saysNotCompared+"the commitment holds no hash of an answer") || strings.Contains(log, saysCompared) {
		t.Errorf("the device says:\n%s", log)
	}
}
