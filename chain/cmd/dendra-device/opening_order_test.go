package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestAskInputOrder(t *testing.T) {
	d := device{jerr: errors.New("old failure")}
	for prompt, want := range map[string]string{
		" \t":      "the prompt is empty",
		"question": "name what the question may cost with --max-dndr: nothing is spent without a bound",
	} {
		out, err := d.ask(t.Context(), options{Prompt: prompt})
		if err == nil || err.Error() != want || out != nil || d.jerr != nil {
			t.Fatalf("prompt %q got %v, %v, journal %v", prompt, out, err, d.jerr)
		}
	}
}

func TestOpeningAtTimeoutHeight(t *testing.T) {
	r := newRig(t, 1, func(f *fakeNet) { f.heightFn = func() int { return 101 } })
	const job = "dev0123456789abcdef0123"
	if err := r.d.record(job, "opening", "escrow_udndr=1000 model=text chain=dendra-fake max_udndr=2000 client="+r.d.addr); err != nil {
		t.Fatal(err)
	}
	if err := r.d.record(job, "open-signed", "tx="+strings.Repeat("A", 64)+" seq=0 fee_udndr=5 limit=101"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		pin, err := r.d.resolveEarlier(t.Context())
		if err != nil || pin == nil || *pin != 0 {
			t.Fatalf("pin %v, error %v", pin, err)
		}
	}
	log := r.journalText()
	if strings.Count(log, " open-released ") != 1 || strings.Contains(log, " open-expired ") {
		t.Fatal(log)
	}
	err := r.d.resumeSettlement(t.Context(), job, "", io.Discard)
	const want = "the journal has no confirmed opening. To resolve it, run ask with the same key and journal. nothing sent"
	if err == nil || err.Error() != want || r.journalText() != log || len(msgsOf(r.f)) != 0 {
		t.Fatalf("settle returned %v, journal %s", err, r.journalText())
	}
}

func TestAskKeepsThePromptWhenTheOpenJobNamesAnotherModel(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.jobModel = "other-model" })
	out, err := r.ask(t, fastOptions("private question"))
	if err == nil || !strings.Contains(err.Error(), `model "other-model"`) || out == nil || out.Settled {
		t.Fatalf("got %+v, %v", out, err)
	}
	if log := r.journalText(); strings.Contains(log, " opened ") || strings.Contains(log, "deliver") {
		t.Fatalf("the prompt left the device: %s", log)
	}
	if sent := msgsOf(r.f); len(sent) != 1 {
		t.Fatalf("messages broadcast: %v", sent)
	}
}
