package seal

import (
	"bytes"
	"testing"
)

// The notice of a miner whose content check refused opens for its own job, session and prompt, and is never an answer.
func TestARefusalOpensForItsOwnJobOnly(t *testing.T) {
	key, prompt, nonce := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{1}, nonceSize), bytes.Repeat([]byte{2}, nonceSize)
	aead, err := AESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	made := func(text string, aad []byte) Sealed {
		return Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte(text), aad)}
	}
	notice := made("", RefusalAAD("job1", prompt))
	if !OpenRefusal("job1", key, prompt, notice) {
		t.Error("the notice of this job does not open")
	}
	if text, err := OpenAnswer("job1", key, prompt, notice); err == nil {
		t.Errorf("the notice is read as the answer %q", text)
	}
	for name, open := range map[string]bool{
		"another job":           OpenRefusal("job2", key, prompt, notice),
		"another session":       OpenRefusal("job1", bytes.Repeat([]byte{8}, 32), prompt, notice),
		"another prompt":        OpenRefusal("job1", key, bytes.Repeat([]byte{3}, nonceSize), notice),
		"a prompt not known":    OpenRefusal("job1", key, nil, notice),
		"a nonce cut short":     OpenRefusal("job1", key, prompt, Sealed{Nonce: nonce[:8], CT: notice.CT}),
		"nothing":               OpenRefusal("job1", key, prompt, Sealed{}),
		"a key of a wrong size": OpenRefusal("job1", key[:5], prompt, notice),
		"a notice with a text":  OpenRefusal("job1", key, prompt, made("why", RefusalAAD("job1", prompt))),
		"an empty answer":       OpenRefusal("job1", key, prompt, made("", []byte("job1"))),
		"an empty answer of v1": OpenRefusal("job1", key, prompt, made("", answerAADv1("job1", prompt))),
		"an empty envelope":     OpenRefusal("job1", key, prompt, made("", answerAADv2("job1", prompt))),
	} {
		if open {
			t.Errorf("%s opens as a refusal", name)
		}
	}
}
