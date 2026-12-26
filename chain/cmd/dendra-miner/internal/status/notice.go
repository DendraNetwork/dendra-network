package status

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type noticeRecord struct {
	Checked       time.Time
	Error, Digest string
	Body          *struct {
		Serial          int64
		Issued, Expires time.Time
		Severity, Text  string
	}
}

func readNotice(dir string) (noticeRecord, bool) {
	var record noticeRecord
	data, err := os.ReadFile(filepath.Join(dir, "notice.json"))
	return record, err == nil && len(data) <= 8192 && json.Unmarshal(data, &record) == nil && !record.Checked.IsZero()
}

func printable(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r > 126 })
}

// ProjectNotice is a signed notice the host has verified.
type ProjectNotice struct {
	Serial         int64
	Severity, Text string
}

var noticeDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// VerifiedNotice returns the notice in force. The host stores a body and its digest only after the signature check, and a
// later failed check leaves both in place until the notice expires.
func VerifiedNotice(dir string) (ProjectNotice, bool) {
	record, ok := readNotice(dir)
	b, now := record.Body, time.Now()
	if !ok || b == nil || !noticeDigest.MatchString(record.Digest) || b.Serial <= 0 || now.Before(b.Issued) || !now.Before(b.Expires) ||
		!slices.Contains([]string{"info", "warning", "critical"}, b.Severity) || b.Text == "" || len(b.Text) > 500 || !printable(b.Text) {
		return ProjectNotice{}, false
	}
	return ProjectNotice{Serial: b.Serial, Severity: b.Severity, Text: b.Text}, true
}

// Notice reads the host's public record. The expiry still applies if cron stops.
func Notice(dir string) string {
	now := time.Now().UTC()
	record, ok := readNotice(dir)
	if !ok {
		return "Not read at " + now.Format(time.RFC3339) + ". No readable visit record."
	}
	at := record.Checked.Format(time.RFC3339)
	b := record.Body
	result := ""
	if record.Error == "" && now.Sub(record.Checked) > 48*time.Hour {
		record.Error = "last check over two days ago"
	}
	switch {
	case b == nil || !now.Before(b.Expires) || b.Text == "":
		if record.Error == "" {
			result = "No notice."
		}
	case now.Before(b.Issued):
		record.Error = "future issue date"
	default:
		result = fmt.Sprintf("%s · %s", b.Severity, b.Text)
	}
	if record.Error != "" {
		result = strings.TrimSpace("Not read at " + at + " (" + record.Error + "). " + result)
	}
	if !printable(strings.ReplaceAll(result, "·", "")) {
		return "Not read at " + at + " (invalid characters)."
	}
	return result
}
