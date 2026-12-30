package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type withdrawalTx struct {
	calls     int
	height    uint64
	confirmed bool
}

func (s *withdrawalTx) Tx(msg string, pos, flags []string) (string, error) {
	if msg != "declare-judge" || strings.Join(pos, " ") != "dm1fixture false" || len(flags) != 0 {
		panic("unexpected withdrawal")
	}
	s.calls++
	return "transaction", nil
}
func (s *withdrawalTx) Fate(out string) (uint64, bool) {
	return s.height, s.confirmed && out == "transaction"
}

func TestWithdrawalWaitsForInclusion(t *testing.T) {
	for _, c := range []withdrawalTx{{height: 0, confirmed: true}, {height: 201}, {height: 201, confirmed: true}} {
		known := false
		w := judgeWithdrawal{dir: t.TempDir(), read: func(string) bool { return known }}
		p := filepath.Join(w.dir, "judge-withdraw")
		token := strings.Repeat("a", 64)
		if err := os.WriteFile(p, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		if !w.turn("dm1fixture", false, &c) || c.calls != 0 {
			t.Fatal("unregistered signer submitted a withdrawal")
		}
		if !w.turn("dm1fixture", true, &c) || c.calls != 0 {
			t.Fatal("unread declaration submitted a withdrawal")
		}
		known = true
		first, second := w.turn("dm1fixture", true, &c), w.turn("dm1fixture", true, &c)
		if !first || !second || c.calls != 1 {
			t.Fatal("draining allowed another declaration")
		}
		b, err := os.ReadFile(p + ".ack")
		if !c.confirmed || c.height == 0 {
			if !os.IsNotExist(err) {
				t.Fatal("unconfirmed withdrawal received a receipt")
			}
			continue
		}
		var r withdrawalReceipt
		if err != nil || json.Unmarshal(b, &r) != nil || r.Miner != "dm1fixture" || r.Height != 201 || r.Request != token {
			t.Fatal("missing included withdrawal")
		}
	}
}
func TestWithdrawalKeepsAnchoredJuries(t *testing.T) {
	for _, doc := range []object{nil, {"pockets_measured": "2"}, {"pockets_measured": "3", "jurors_locked_count": true}} {
		if (&chain{}).clearedJuries(doc, "dm1fixture", "201") == nil {
			t.Fatalf("unread or locked jury approved: %v", doc)
		}
	}
	if err := (&chain{}).clearedJuries(object{"pockets_measured": "3"}, "dm1fixture", "201"); err != nil {
		t.Fatal(err)
	}
}

func TestWithdrawalChecksEachAnchoredJury(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dendrad")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, redo string
		pass       bool
	}{
		{"other jurors", `{"members":["dm1other"]}`, true},
		{"own redo seat", `{"members":["dm1fixture"]}`, false},
		{"incomplete jury count", `{"members":[]}`, false},
		{"unread jury", `invalid`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := `#!/bin/sh
case " $* " in *" --height 201 "*) ;; *) exit 2;; esac
case " $* " in
 *" list-job "*) echo '{"job":[{"job_id":"job1","state":"paid+disputed"}],"pagination":{}}';;
 *" audit-committee "*" --redo "*) echo '` + tc.redo + `';;
 *" audit-committee "*) echo '{"members":["dm1audit"]}';;
 *) exit 2;;
esac
`
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			c := &chain{}
			err := c.clearedJuries(object{"pockets_measured": "3", "jurors_locked_count": "2"}, "dm1fixture", "201")
			if (err == nil) != tc.pass {
				t.Fatalf("withdrawal with %s: %v", tc.name, err)
			}
		})
	}
}

func TestWithdrawalRetryUsesIncludedReceipt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	path := filepath.Join(dir, "judge-withdraw")
	token := strings.Repeat("b", 64)
	receipt := withdrawalReceipt{token, "dm1fixture", 201}
	ack, _ := json.Marshal(receipt)
	for name, content := range map[string]string{
		"judge-withdraw": token, "judge-withdraw.ack": string(ack),
		"dendrad": `#!/bin/sh
case " $* " in
 *" status "*) echo '{"SyncInfo":{"latest_block_height":"205"}}';;
 *" miner-judge --help "*) printf 'Usage:\n  dendrad query jobs miner-judge [flags]\n';;
 *" miner-judge "*" --height 205 "*) echo '{}';;
 *" held-summary --height 205 "*) echo '{"pockets_measured":"3"}';;
 *) exit 2;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A second signed request gets a receipt in this fixture, just as a live
	// seat would respond. Both the request and its original fee should suffice.
	done := make(chan struct{})
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
				b, _ := os.ReadFile(path)
				if string(b) != token && len(b) == len(token) {
					fresh, _ := json.Marshal(withdrawalReceipt{string(b), receipt.Miner, 201})
					if err := publishFixture(path+".ack", string(fresh)); err != nil {
						t.Error(err)
					}
					return
				}
			}
		}
	}()
	err := withdrawJudge(&chain{})
	close(done)
	<-waited
	b, _ := os.ReadFile(path)
	if string(b) != token {
		t.Fatal("retry requested another signed withdrawal after inclusion")
	}
	if err != nil {
		t.Fatalf("the later block cleared this worker's jury: %v", err)
	}
}
