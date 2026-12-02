package main

// F15 on the juror: the answer hash a primary commit carries (Commit.answer_hash, x/jobs/types/answer_hash.go) binds
// the exact bytes of the answer the miner committed to. The anchor alone cannot: a reveal edited by one digit stays
// above judgeAnchorIdentityCos (the W4 case of the harness), so the juror judged an answer never committed.
// These cases replay the harness's decision path (judgeMemo.revealed) on a commit of the old prompt_commit form, the
// kit's digest absent, so that only the chain's answer_hash can stop the edited reveal.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// shippedCommitAnswerUnread is the value the package gives commitAnswerUnread, kept before init below replaces it.
var shippedCommitAnswerUnread = commitAnswerUnread

// The package's benches read their commits from fakes, never from a dendrad: the juror's question "can my dendrad show
// answer_hash" is answered yes here, and the cases below answer it each way on purpose.
func init() { commitAnswerUnread = func() bool { return false } }

func TestCommitAnswerUnreadIsThePresenceReading(t *testing.T) {
	if reflect.ValueOf(shippedCommitAnswerUnread).Pointer() != reflect.ValueOf(presence.CommitAnswerUnread).Pointer() {
		t.Fatal("the juror does not ask presence.CommitAnswerUnread")
	}
}

// f15Unhashed is what judgeMemo.revealed decides on one harness case whose commit carries no answer hash (the field
// absent from the fields read), with unread the answer of commitAnswerUnread.
func f15Unhashed(t *testing.T, c harnessCase, unread bool) judgeResult {
	t.Helper()
	saved := commitAnswerUnread
	t.Cleanup(func() { commitAnswerUnread = saved })
	commitAnswerUnread = func() bool { return unread }
	delivered := c.answer
	if c.delivered != "" {
		delivered = c.delivered
	}
	job := "job-" + c.cid
	anchor := featureEmbed(delivered)
	pc := digest([]byte(harnessSalt + "|" + c.question))
	f := harnessFake(c, nil)
	f.fields = func(string) (object, error) { return object{"prompt": pc, "result": anchor}, nil }
	f.root = func(string) (string, error) { return anchor, nil }
	f.embed = func(s string) (string, error) { return featureEmbed(s), nil }
	cfg := defaultJudgeConfig()
	cfg.genDelay = 0
	cap := 96
	var memo judgeMemo
	r, err := memo.revealed(job, f15Primary, "harness-judge",
		object{"prompt": c.question, "answer": c.answer, "psalt": harnessSalt}, &cap, cfg, f)
	if err != nil {
		t.Fatal(c.cid, err)
	}
	return r
}

// A juror whose dendrad cannot show answer_hash, on a chain that may carry it, abstains on a commit that shows none:
// the edited reveal (W4) that the embedding passes is no longer judged, and neither is an honest one. With a dendrad
// that reads the field, an absent hash is an earlier kit's commit and the path of before judges it: the W4 case is
// then judged, which is what the abstention prevents.
func TestF15UnreadAnswerHashAbstains(t *testing.T) {
	for _, id := range []string{"w4-edited-reveal", "honest-exact"} {
		c := harnessByID(id)
		if r := f15Unhashed(t, c, true); r.Verdict != judgeUnknown || r.Stage != "answer-hash-unread" {
			t.Errorf("%s, dendrad without the field: %v %s", id, r.Verdict, r.Stage)
		}
	}
	if r := f15Unhashed(t, harnessByID("w4-edited-reveal"), false); r.Stage == "answer-hash-unread" || r.Stage == "answer-mismatch" || r.Verdict == judgeUnknown {
		t.Errorf("an earlier kit's commit, dendrad reading the field: %v %s (the bench measures nothing)", r.Verdict, r.Stage)
	}
}

// G154: a commit whose result is the hash of an embedding leaves no vector to anchor the reveal on, so only the
// answer hash binds the answer. Without one (a commit a jobs 5 chain would refuse, read from a dendrad that shows the
// field), even the honest answer is not judged, before the digest deadline too: no vote rests on a question
// commitment alone. The same reveal on a commit that carries the answer hash is judged (the twin).
func TestG154HashRootWithoutTheAnswerHashAbstains(t *testing.T) {
	c := harnessByID("honest-exact")
	saved := commitAnswerUnread
	t.Cleanup(func() { commitAnswerUnread = saved })
	commitAnswerUnread = func() bool { return false }
	job := "job-" + c.cid
	pc := digest([]byte(harnessSalt + "|" + c.question))
	root := strings.Repeat("4d", 32)
	for _, withHash := range []bool{false, true} {
		fields := object{"prompt": pc, "result": root}
		if withHash {
			fields["answer_hash"] = specAnswerHash(job, f15Primary, "", harnessSalt, []byte(c.answer))
		}
		f := harnessFake(c, nil)
		f.fields = func(string) (object, error) { return fields, nil }
		f.root = func(string) (string, error) { return root, nil }
		f.embed = func(s string) (string, error) { return featureEmbed(s), nil }
		cfg := defaultJudgeConfig()
		cfg.genDelay = 0
		cap := 96
		var memo judgeMemo
		r, err := memo.revealed(job, f15Primary, "harness-judge",
			object{"prompt": c.question, "answer": c.answer, "psalt": harnessSalt}, &cap, cfg, f)
		if err != nil {
			t.Fatal(err)
		}
		if !withHash && (r.Verdict != judgeUnknown || r.Stage != "answer-unbound") {
			t.Errorf("a hash root without the answer hash was judged: %v %s", r.Verdict, r.Stage)
		}
		if withHash && (r.Verdict != judgeTrue || !r.Bound) {
			t.Errorf("the twin with the answer hash was not judged: %v %s bound=%v", r.Verdict, r.Stage, r.Bound)
		}
	}
}

// specAnswerHash is the specification of the answer hash written again from its text, independent of the code under
// test: SHA-256, in lowercase hex, of six parts each preceded by its length as 8 big-endian bytes.
func specAnswerHash(job, miner, weights, salt string, answer []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte("dendra/answer-hash/v1"), []byte(job), []byte(miner), []byte(weights), []byte(salt), answer} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

const f15Primary = "m-prim"

// f15Posted is what judgeMemo.revealed decides on one harness case whose commit carries the answer hash of the
// delivered answer under weights, and names weights in its weights_hash. answerHash, when not empty, replaces the
// hash the commit carries.
func f15Posted(t *testing.T, c harnessCase, weights, answerHash string) judgeResult {
	t.Helper()
	delivered := c.answer
	if c.delivered != "" {
		delivered = c.delivered
	}
	job := "job-" + c.cid
	if answerHash == "" {
		answerHash = specAnswerHash(job, f15Primary, weights, harnessSalt, []byte(delivered))
	}
	anchor := featureEmbed(delivered)
	pc := digest([]byte(harnessSalt + "|" + c.question))
	f := harnessFake(c, nil)
	f.fields = func(string) (object, error) {
		return object{"prompt": pc, "result": anchor, "answer_hash": answerHash, "weights_hash": weights}, nil
	}
	f.root = func(string) (string, error) { return anchor, nil }
	f.embed = func(s string) (string, error) { return featureEmbed(s), nil }
	cfg := defaultJudgeConfig()
	cfg.genDelay = 0
	cap := 96
	var memo judgeMemo
	r, err := memo.revealed(job, f15Primary, "harness-judge",
		object{"prompt": c.question, "answer": c.answer, "psalt": harnessSalt}, &cap, cfg, f)
	if err != nil {
		t.Fatal(c.cid, err)
	}
	return r
}

// The reveal edited by one digit clears the cosine (the hole of the anchor) and, on a commit that carries the answer
// hash of the answer committed, abstains at answer-mismatch: no vote.
func TestF15EditedRevealAbstainsOnTheAnswerHash(t *testing.T) {
	c := harnessByID("w4-edited-reveal")
	if c.answer == c.delivered || !(*judgeAnchorOf(t, c) >= judgeAnchorIdentityCos) {
		t.Fatal("the edited reveal no longer clears the cosine: the bench measures nothing")
	}
	for _, weights := range []string{"", strings.Repeat("ab", 32)} {
		r := f15Posted(t, c, weights, "")
		if r.Verdict != judgeUnknown || r.Stage != "answer-mismatch" {
			t.Errorf("weights %q: edited reveal judged: %v %s", weights, r.Verdict, r.Stage)
		}
	}
}

// The honest answer opens the hash: the juror judges it, and the binding counts as bound (match-bound), also past the
// deadline from which no vote rests on a cosine alone, without the kit's digest in prompt_commit.
func TestF15HonestAnswerOpensTheHash(t *testing.T) {
	c := harnessByID("honest-exact")
	for _, weights := range []string{"", strings.Repeat("cd", 32)} {
		r := f15Posted(t, c, weights, "")
		if r.Verdict != judgeTrue || r.Stage != "sc-valid" || !r.Bound {
			t.Errorf("weights %q: honest answer %v %s bound=%v", weights, r.Verdict, r.Stage, r.Bound)
		}
	}
	t.Setenv("DENDRA_KIT_MIN", fmt.Sprint(judgeAnswerDigestKit))
	t.Setenv("DENDRA_KIT_DEADLINE", "2020-01-01T00:00:00Z")
	if r := f15Posted(t, c, "", ""); r.Verdict != judgeTrue || r.Stage != "sc-valid" || !r.Bound {
		t.Errorf("past the digest deadline: %v %s bound=%v", r.Verdict, r.Stage, r.Bound)
	}
}

// The hash opens only on the commit's own fields: the job, the primary, the weights_hash the commit names and the
// revealed salt. A hash computed over any other value of one of them does not open, and the juror abstains.
func TestF15HashBindsEveryField(t *testing.T) {
	c := harnessByID("honest-exact")
	job := "job-" + c.cid
	weights := strings.Repeat("ef", 32)
	answer := []byte(c.answer)
	for label, h := range map[string]string{
		"other weights":   specAnswerHash(job, f15Primary, strings.Repeat("ee", 32), harnessSalt, answer),
		"no weights":      specAnswerHash(job, f15Primary, "", harnessSalt, answer),
		"other job":       specAnswerHash(job+"x", f15Primary, weights, harnessSalt, answer),
		"other primary":   specAnswerHash(job, f15Primary+"x", weights, harnessSalt, answer),
		"other salt":      specAnswerHash(job, f15Primary, weights, harnessSalt+"x", answer),
		"trailing space":  specAnswerHash(job, f15Primary, weights, harnessSalt, append(append([]byte{}, answer...), ' ')),
		"upper case form": strings.ToUpper(specAnswerHash(job, f15Primary, weights, harnessSalt, answer)),
	} {
		if r := f15Posted(t, c, weights, h); r.Verdict != judgeUnknown || r.Stage != "answer-mismatch" {
			t.Errorf("%s: %v %s", label, r.Verdict, r.Stage)
		}
	}
}
