package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// keptDelivery lets settle open the same relay responses that ask could open.
type keptDelivery struct {
	Members   []string
	Delivered []string // miners whose prompts may have reached the relay
	Sessions  map[string]session
}

func (j *journal) jobFile(jid, suffix string) string {
	return filepath.Join(filepath.Dir(j.path), jid+suffix)
}

func (j *journal) saveDelivery(jid string, members []string, sessions map[string]session) error {
	data, err := json.Marshal(keptDelivery{Members: members, Delivered: members, Sessions: sessions})
	if err != nil {
		return err
	}
	defer clear(data)
	return j.saveJobFile(jid, ".delivery.json", data)
}

// saveJobFile publishes the file only after all of it has been written.
func (j *journal) saveJobFile(jid, suffix string, data []byte) error {
	if j == nil || j.path == "" {
		return errors.New("the device home is unavailable")
	}
	path := j.jobFile(jid, suffix)
	f, err := os.CreateTemp(filepath.Dir(path), "."+jid+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := writeJobFile(f, data); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func writeJobFile(f interface {
	io.WriteCloser
	Sync() error
}, data []byte) error {
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Sync(), f.Close())
}

func (j *journal) readJobFile(jid, suffix string) ([]byte, error) {
	path := j.jobFile(jid, suffix)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the saved job file is not a regular file")
	}
	if err := checkPrivateFile(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRelayBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxRelayBody {
		return nil, errors.New("the saved job file is empty or too large")
	}
	return data, nil
}

func (d *device) keepAnswer(jid string, v verdict) (saved bool, err error) {
	if len(v.doubted) > 0 { // before the answer is there: settle may be the one that shows it
		if err := d.record(jid, otherWordsStep, strings.Join(v.doubted, ",")); err != nil {
			return false, fmt.Errorf("job %s: %w. Restore journal write access, then run settle %s", jid, err, jid)
		}
	}
	if err := d.journal.saveJobFile(jid, ".answer", []byte(v.answer)); err != nil {
		return false, fmt.Errorf("job %s: saving the verified answer failed (%w). To finish, run settle %s", jid, err, jid)
	}
	if err := d.recordSavedAnswer(jid, strings.Join(v.members, ",")); err != nil {
		return true, err
	}
	d.removeDelivery(jid)
	return true, nil
}

func (d *device) removeDelivery(jid string) {
	path := d.journal.jobFile(jid, ".delivery.json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.say("job %s: removing %q failed (%v). The session keys stay in that file. Once you confirm payment, remove it yourself", jid, path, err)
	}
}

const savedVerificationStep = "verified-saved"
const recoveredSavedAnswer = "saved answer"

// otherWordsStep names the miners of a saved answer that committed to another one.
const otherWordsStep = "other-words"

func (d *device) recordSavedAnswer(jid, evidence string) error {
	err := d.record(jid, savedVerificationStep, evidence)
	if err == nil {
		err = d.record(jid, "verified", evidence)
	}
	if err != nil {
		return fmt.Errorf("the verified answer was saved in %q, but recording it failed (%w). Restore journal write access and run settle %s",
			d.journal.jobFile(jid, ".answer"), err, jid)
	}
	return nil
}

func printAnswer(out io.Writer, answer string, raw bool) error {
	if !raw {
		answer = safeText(answer)
	}
	_, err := fmt.Fprintln(out, answer)
	return err
}

func (j *journal) readDelivery(jid, delivered string) (keptDelivery, error) {
	var delivery keptDelivery
	data, err := j.readJobFile(jid, ".delivery.json")
	if err != nil {
		return delivery, fmt.Errorf("read saved delivery: %w", err)
	}
	defer clear(data)
	if err := json.Unmarshal(data, &delivery); err != nil || len(delivery.Members) == 0 ||
		len(delivery.Delivered) == 0 || strings.Join(delivery.Delivered, ",") != delivered {
		return delivery, errors.New("the saved delivery does not match the journal")
	}
	for _, mid := range delivery.Delivered {
		s := delivery.Sessions[mid]
		if len(s.Key) != 32 || len(s.PromptNonce) != 12 {
			return delivery, errors.New("the saved delivery has no usable session for a delivered miner")
		}
	}
	return delivery, nil
}

func (d *device) recoverAnswer(ctx context.Context, jid, model string, delivery keptDelivery) (verdict, error) {
	o := defaultOptions()
	answers := d.collect(ctx, jid, delivery.Delivered, delivery.Sessions, o)
	v := d.verifyEngagement(ctx, jid, &quote{Model: model}, delivery.Members, answers, o)
	if len(v.members) == 0 {
		advice := fmt.Sprintf("Check the original relay's retention and the commitment. If the relay still has the answer, retry settle %s with that relay", jid)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			advice += ". Increase --timeout if the answer or commitment is still arriving"
		}
		return verdict{}, fmt.Errorf("the saved delivery did not yield a verified answer (%s). %s", v.why, advice)
	}
	return v, nil
}
