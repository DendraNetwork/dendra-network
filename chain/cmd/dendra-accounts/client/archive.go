package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"time"
)

var errPartialReply = errors.New("the archive ends with an unrelated partial reply")

// The caller holds the workload directory lock. A crash after Sync but before the
// checkpoint is cleared leaves a complete line that the next pass recognizes.
func finishArchive(path string, s *state) error {
	if err := archiveAnswer(filepath.Dir(path), *s.Unarchived); err != nil {
		return fmt.Errorf("cannot archive the checkpointed reply: %w", err)
	}
	s.Unarchived = nil
	return saveState(path, *s)
}

func archiveAnswer(dir string, line answerLine) error {
	at, err := time.Parse(time.RFC3339, line.Time)
	if err != nil || line.ID == "" || (line.JobID == "" && line.Occurrence == "") {
		return errors.New("the reply needs a timestamp, prompt ID and job or occurrence ID")
	}
	return appendReply(filepath.Join(dir, archiveName(at)), line)
}

func archiveName(at time.Time) string {
	return "answers-" + at.UTC().Format(time.DateOnly) + ".jsonl"
}

func appendReply(path string, line answerLine) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := json.Marshal(line)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	old, tail, err := findReply(f, line.JobID, line.Occurrence)
	if err != nil {
		return err
	}
	if old != nil {
		if !sameReply(*old, line) {
			return errors.New("the archive already holds a different reply with the same ID")
		}
	} else {
		// A torn final append can be completed only from its exact saved bytes.
		if !bytes.HasPrefix(raw, tail) {
			return errPartialReply
		}
		if _, err := f.Write(raw[len(tail):]); err != nil {
			return err
		}
	}
	return syncArchive(f)
}

func syncArchive(f *os.File) error {
	if err := f.Sync(); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(f.Name()))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func sameReply(old, line answerLine) bool {
	// A legacy backup has only the job ID.
	if old.Occurrence == "" || line.Occurrence == "" {
		old.Occurrence, line.Occurrence = "", ""
	}
	return reflect.DeepEqual(old, line)
}

// Read through EOF to detect duplicate IDs and a torn final row. Bound the allocation even for a damaged
// archive with no newline. JSON escaping can expand the gateway response.
const maxArchiveRow = 8 * maxAnswerBytes

func findReply(f *os.File, job, occurrence string) (*answerLine, []byte, error) {
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), maxArchiveRow)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if end := bytes.IndexByte(data, '\n'); end >= 0 {
			return end + 1, data[:end+1], nil
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	var match *answerLine
	for scan.Scan() {
		row := scan.Bytes()
		if row[len(row)-1] != '\n' {
			return match, row, scan.Err()
		}
		var old answerLine
		if err := json.Unmarshal(row, &old); err != nil {
			return nil, nil, fmt.Errorf("unreadable archive row: %w", err)
		}
		if (job != "" && job == old.JobID) || (occurrence != "" && occurrence == old.Occurrence) {
			if match != nil {
				return nil, nil, errors.New("multiple archived replies match the same ID")
			}
			match = &old
		}
	}
	return match, nil, scan.Err()
}

type archiveSearch struct {
	reply    *answerLine
	tornPath string
	tail     []byte
}

// Check every complete match for uniqueness. Only the two historical filenames
// can contain a torn append of a supplied original.
func archivedReply(dir, job, occurrence string, inspectTails ...string) (archiveSearch, error) {
	var found archiveSearch
	entries, err := os.ReadDir(dir)
	if err != nil {
		return found, err
	}
	for _, entry := range entries {
		match, _ := filepath.Match("answers-????-??-??.jsonl", entry.Name())
		if !match {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		f, err := os.Open(path)
		if err != nil {
			return found, err
		}
		line, tail, err := findReply(f, job, occurrence)
		if err == nil && line != nil {
			err = syncArchive(f)
		}
		f.Close()
		if err != nil {
			return found, fmt.Errorf("%s: %w", path, err)
		}
		if line != nil {
			if found.reply != nil {
				return found, fmt.Errorf("multiple archives match the same ID at %s", path)
			}
			found.reply = line
		}
		if len(tail) > 0 && slices.Contains(inspectTails, entry.Name()) {
			if found.tornPath != "" {
				return found, fmt.Errorf("repair ambiguous partial replies in %s and %s", found.tornPath, path)
			}
			found.tornPath, found.tail = path, tail
		}
	}
	return found, nil
}

// Recovery only reads local evidence. Older checkpoints omitted the answer,
// so restoring such a line requires an original record supplied by the owner.
func recoverArchive(dir string, files []string) error {
	if dir == "" || len(files) > 1 {
		return errors.New("set DENDRA_WORKLOAD_DATA_DIR and use --recover-archive [original-reply.json]")
	}
	lock, err := lockData(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	path := filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s, err := decodeState(raw)
	if err != nil {
		if len(files) == 1 && legacyBudget(raw) {
			return restoreOriginal(dir, files[0])
		}
		return err
	}
	archiveErr := finishWorkerArchives(path, s)
	if archiveErr != nil && (len(files) == 0 || !errors.Is(archiveErr, errPartialReply)) {
		return archiveErr
	}
	if len(files) == 1 {
		if err := restoreOriginal(dir, files[0]); err != nil {
			return err
		}
		if archiveErr != nil {
			s, err = loadState(path)
			if err != nil {
				return err
			}
			if err := finishWorkerArchives(path, s); err != nil {
				return err
			}
		}
	}
	workers := []int{0}
	for i := range s.Slots {
		workers = append(workers, i)
	}
	for _, i := range workers {
		s, err := loadWorker(path, i)
		if err != nil {
			return err
		}
		if err := recoverReservedReply(dir, path, &s, len(files) == 0); err != nil {
			return err
		}
	}
	return nil
}

func recoverReservedReply(dir, path string, s *state, requireArchive bool) error {
	if s.Version == 2 && s.Pending == "unresolved" {
		return recoverOccurrence(dir, path, s)
	}
	if s.Pending == "" || !requireArchive && !s.AwaitingReply {
		return nil
	}
	var occurrence string
	if s.AwaitingReply {
		occurrence = s.Pending
	}
	found, err := archivedReply(dir, s.Pending, occurrence)
	if err != nil {
		return err
	}
	line := found.reply
	if line == nil {
		if requireArchive {
			return fmt.Errorf("no archived reply for job %s", s.Pending)
		}
		return nil
	}
	if s.AwaitingReply {
		if _, err := time.Parse(time.RFC3339, line.Time); err != nil {
			return fmt.Errorf("invalid archived occurrence time: %w", err)
		}
		if s.Active == nil || line.JobID != s.Pending || line.Occurrence != s.Pending || line.ID != s.Active.ID || line.Expect != s.Active.Expect {
			return fmt.Errorf("archived reply does not match the reservation for job %s", s.Pending)
		}
		// A local backup can restore the text. The private journal and
		// indexed debits still determine whether the reservation clears.
		if line.Error == "" {
			s.Active.Answer, s.Active.Match = &line.Answer, &line.Match
			s.Active.MinerID = line.MinerID
		}
		s.AwaitingReply = false
		if err := saveState(path, *s); err != nil {
			return err
		}
	}
	return nil
}

// The public gateway assigned the job ID after dispatch in version 2.
func recoverOccurrence(dir, path string, s *state) error {
	if s.PendingOccurrence == "" {
		return errors.New("the unresolved payment has no recorded occurrence")
	}
	found, err := archivedReply(dir, "", s.PendingOccurrence)
	if err != nil {
		return err
	}
	line := found.reply
	if line == nil || line.ID == "" || line.JobID == "" || line.JobID == "unresolved" || line.Error != "" {
		return errors.New("no completed archived job for the reserved occurrence")
	}
	if _, err := time.Parse(time.RFC3339, line.Time); err != nil {
		return fmt.Errorf("invalid archived occurrence time: %w", err)
	}
	s.Pending, s.PendingOccurrence = line.JobID, ""
	return saveState(path, *s)
}

// Recognize the complete pre-versioned state only for an offline archive import.
func legacyBudget(raw []byte) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 7 {
		return false
	}
	var day string
	if json.Unmarshal(fields["day"], &day) != nil {
		return false
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return false
	}
	for _, key := range []string{"day_start_udndr", "day_carried_udndr", "spent_udndr", "last_udndr", "questions", "next"} {
		if _, err := strconv.ParseUint(string(fields[key]), 10, 63); err != nil {
			return false
		}
	}
	return true
}

func restoreOriginal(dir, original string) error {
	f, err := os.Open(original)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxArchiveRow+1))
	if err != nil {
		return err
	}
	if len(raw) > maxArchiveRow {
		return errors.New("oversized original reply")
	}
	var line answerLine
	if err := json.Unmarshal(raw, &line); err != nil {
		return err
	}
	if line.JobID == "" || line.Answer == "" || line.Error != "" {
		return errors.New("a legacy restore requires the original completed reply with its job ID")
	}
	at, err := time.Parse(time.RFC3339, line.Time)
	if err != nil || line.ID == "" {
		return errors.New("invalid original timestamp or prompt ID")
	}
	at = at.UTC()
	found, err := archivedReply(dir, line.JobID, line.Occurrence, archiveName(at), archiveName(at.AddDate(0, 0, 1)))
	if err != nil {
		return err
	}
	if found.tornPath != "" {
		if found.reply != nil || !identifiesReply(found.tail, line) {
			return fmt.Errorf("repair %s: the partial reply cannot be attributed uniquely to this original", found.tornPath)
		}
		// appendReply verifies that every byte is an exact prefix before writing.
		if err := appendReply(found.tornPath, line); err != nil {
			return fmt.Errorf("%s: %w", found.tornPath, err)
		}
		return nil
	}
	if found.reply != nil {
		if !sameReply(*found.reply, line) {
			return errors.New("an archived job conflicts with the original reply")
		}
		return nil
	}
	return archiveAnswer(dir, line)
}

// Timestamps and prompt IDs can recur. Require a complete job or occurrence
// field before assigning a torn historical append to this particular reply.
func identifiesReply(tail []byte, line answerLine) bool {
	dec := json.NewDecoder(bytes.NewReader(tail))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return false
		}
		var want string
		switch key {
		case "job_id":
			want = line.JobID
		case "occurrence":
			want = line.Occurrence
		default:
			continue
		}
		var id string
		if want != "" && json.Unmarshal(value, &id) == nil && id == want {
			return true
		}
	}
	return false
}
