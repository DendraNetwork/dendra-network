package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitMigrationReadback(t *testing.T) {
	for _, match := range []bool{false, true} {
		k := testKeyring(t, "miner")
		t.Setenv("DENDRA_KEYRING_DIR", k.Dir)
		t.Setenv("DENDRA_MINER_PASSPHRASE", "")
		pass := filepath.Join(k.Dir, "pass")
		if err := os.WriteFile(pass, []byte("fixture only\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", pass)
		target := address
		if !match {
			target = "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0"
		}
		fake(t, `dir="`+k.Dir+`"
if [ "$2" = export ]
then
 echo "-----begin fixture-----" | tr a-z A-Z
 echo "-----END fixture-----"
elif [ "$2" = import ]
then
 test -s "$4" || exit 1
 mkdir "$dir/keyring-file"
 touch "$dir/keyring-file/miner.info"
elif [ -e "$dir/keyring-file/miner.info" ]
then
 echo "`+target+`"
else
 echo "`+address+`"
fi`)
		var out bytes.Buffer
		code := Migrate(k.Dir, &out)
		source, dest := "keyring-test", "keyring-file"
		if match {
			want := "verified=miner " + address + "\nremoved=keyring-test\nresult=migrated\nkeys=1\n"
			if code != 0 || out.String() != want {
				t.Fatal(code, out.String())
			}
			source, dest = dest, source
		} else if code != 1 || !strings.Contains(out.String(), "reads back") || !strings.Contains(out.String(),
			"rolled_back=") {
			t.Fatal(code, out.String())
		}
		if _, err := os.Stat(filepath.Join(k.Dir, source, "miner.info")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(k.Dir, dest)); !os.IsNotExist(err) {
			t.Fatalf("%s still present after migration, stat error %v", dest, err)
		}
	}
}
