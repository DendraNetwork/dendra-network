package judgerole

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnreadableFloorRefusesSeat(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "proc"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemTotal: 25600000 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"bad", "23000", "025000", " 30000 ", "24000.5", "9999999999", "0"} {
		r := Reader{Root: root, Getenv: envGetter(map[string]string{MinRAMEnv: raw})}
		result := r.Read()
		if result.Gate != GateUnknown || result.Role != Unread || !strings.Contains(result.Why, raw) || !strings.Contains(result.Why, "24000") {
			t.Errorf("seat for %q: %+v", raw, result)
		}
	}
}
