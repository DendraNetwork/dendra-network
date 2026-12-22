package status

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Notice reads the host's public record. The expiry still applies if cron stops.
func Notice(dir string) string {
	now := time.Now().UTC()
	var record struct {
		Checked time.Time
		Error   string
		Body    *struct {
			Issued, Expires time.Time
			Severity, Text  string
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "notice.json"))
	if err != nil || len(data) > 8192 || json.Unmarshal(data, &record) != nil || record.Checked.IsZero() {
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
	for _, r := range result {
		if r < ' ' || r > 126 && r != '·' {
			return "Not read at " + at + " (invalid characters)."
		}
	}
	return result
}
