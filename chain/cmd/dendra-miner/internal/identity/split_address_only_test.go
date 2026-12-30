package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSplitRefuseAddressOnlyMigration(t *testing.T) {
	for _, backup := range []bool{false, true} {
		k := testKeyring(t)
		t.Setenv("DENDRA_KEYRING_DIR", k.Dir)
		t.Setenv("DENDRA_MINER_PASSPHRASE", "")
		pass := filepath.Join(k.Dir, "pass")
		t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", pass)
		if err := os.WriteFile(pass, []byte("fixture only\n"), 0600); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"00112233445566778899aabbccddeeff00112233.address": "miner.info"}
		if backup {
			files["miner.info.bak"] = "saved key record"
		}
		src := filepath.Join(k.Dir, "keyring-test")
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		code := Migrate(k.Dir, &out)
		const want = "result=refused\nwhy=no key records found in keyring-test: nothing was migrated\n"
		if code != 2 || out.String() != want {
			t.Errorf("got %d %q, want refusal and %q", code, out.String(), want)
		}
		for name, body := range files {
			got, err := os.ReadFile(filepath.Join(src, name))
			if err != nil || string(got) != body {
				t.Errorf("lost %s: %q, %v", name, got, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(k.Dir, "keyring-file")); !os.IsNotExist(err) {
			t.Errorf("destination touched: %v", err)
		}
	}
}
