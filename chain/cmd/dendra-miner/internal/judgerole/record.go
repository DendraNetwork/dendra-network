package judgerole

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// RecordSchema is the version of the record file.
const RecordSchema = 1

// RecordPath is the record of one identity, beside the state document: the counterpart of the line
// DENDRA_MINER_JUDGE that join.sh writes into the kit's .env at each pass.
func RecordPath(statusPath, id string) string {
	return filepath.Join(filepath.Dir(statusPath), "judge-role-"+id+".json")
}

type recordFile struct {
	Schema int    `json:"schema"`
	Role   string `json:"role"`
	At     int64  `json:"at"`
}

// WriteRecord writes the role just decided, on or off (a role that is unread is never recorded), through a synced
// temporary file renamed over the record, mode 0600.
func WriteRecord(path string, role Role, now time.Time) error {
	if role != On && role != Off {
		return fmt.Errorf("the role %q is not one a record holds", role)
	}
	b, err := json.Marshal(recordFile{Schema: RecordSchema, Role: string(role), At: now.Unix()})
	if err != nil {
		return err
	}
	return wire.PrivateWrite(path, append(b, '\n'))
}

// ReadRecord reads the record at path. A file that is not there is absent. One that cannot be read, is no JSON
// object, has another schema or names no role of on and off is unreadable, never absent: the decision that depends
// on it then reads nothing.
func ReadRecord(path string) (Record, string) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return RecordAbsent, ""
	}
	if err != nil {
		return RecordUnreadable, fmt.Sprintf("%s could not be read (%v)", path, err)
	}
	var f recordFile
	if err := json.Unmarshal(b, &f); err != nil {
		return RecordUnreadable, fmt.Sprintf("%s is no JSON object (%v)", path, err)
	}
	if f.Schema != RecordSchema {
		return RecordUnreadable, fmt.Sprintf("%s has schema %d, not %d", path, f.Schema, RecordSchema)
	}
	switch Role(f.Role) {
	case On:
		return RecordOn, ""
	case Off:
		return RecordOff, ""
	}
	return RecordUnreadable, fmt.Sprintf("%s names the role %q, neither on nor off", path, f.Role)
}
