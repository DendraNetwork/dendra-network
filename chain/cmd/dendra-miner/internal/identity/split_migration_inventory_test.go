package identity

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

const splitIndex = "0102030405060708090a0b0c0d0e0f1011121314.address"
const splitOrphan = "00112233445566778899aabbccddeeff00112233.address"

func splitPut(t *testing.T, dir, file, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func splitCheckFile(t *testing.T, dir, file, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil || string(got) != want {
		t.Errorf("%s changed or missing, read error %v", file, err)
	}
}

// A lookup by name can still succeed when the address index is missing or points elsewhere.
func splitIndexedRing(t *testing.T, duringShow string) (string, string) {
	t.Helper()
	k := testKeyring(t, "miner")
	splitPut(t, k.Dir, "keyring-test/"+splitIndex, "miner.info")
	splitPut(t, k.Dir, "pass", "fixture only\n")
	t.Setenv("DENDRA_KEYRING_DIR", k.Dir)
	t.Setenv("MINER_WORLD", k.Dir)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", filepath.Join(k.Dir, "pass"))
	dir := fake(t, `set -e
cd "${MINER_WORLD:?}"
case "$2" in
export)
 echo "-----begin fixture-----" | tr a-z A-Z
 echo "-----END fixture-----"
 ;;
import)
 test -s "$4"
 mkdir keyring-file
 printf encrypted > keyring-file/miner.info
 printf index > keyring-file/`+splitIndex+`
 ;;
show)
 `+duringShow+`
 echo "`+address+`"
 ;;
*)
 exit 1
 ;;
esac`)
	return k.Dir, dir
}

func splitFailureTwice(t *testing.T, dir, file string, want int) {
	t.Helper()
	result := "result=refused\nwhy="
	if want == 1 {
		result = "result=failed\nwhy="
	}
	var first string
	for attempt := range 2 {
		var out bytes.Buffer
		code := Migrate(dir, &out)
		got := out.String()
		if code != want || !strings.HasPrefix(got, result) || !strings.Contains(got, file) ||
			!strings.Contains(got, "Back up") || !strings.Contains(got, "before retrying") {
			t.Errorf("want exit %d and recovery advice for %q, got %d %q", want, file, code, got)
		}
		if attempt == 1 && got != first {
			t.Errorf("retry changed %q to %q", first, got)
		}
		first = got
		splitCheckFile(t, dir, "keyring-test/miner.info", "fixture")
		splitCheckFile(t, dir, "keyring-test/"+splitIndex, "miner.info")
	}
}

func TestSplitMigrationInventory(t *testing.T) {
	names := []string{
		splitOrphan, "second.info.bak", ".notes", "notes\nresult=migrated", "folder", "link",
		"-flag.info", address + ".info",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			dir, log := splitIndexedRing(t, "")
			file := filepath.Join("keyring-test", name)
			path := filepath.Join(dir, file)
			switch name {
			case "folder":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				splitPut(t, path, "backup", "saved")
			case "link":
				if err := os.Symlink("missing", path); err != nil {
					t.Fatal(err)
				}
			default:
				splitPut(t, dir, file, "second.info")
			}
			splitFailureTwice(t, dir, strings.ReplaceAll(file, "\n", `\n`), 2)
			switch name {
			case "folder":
				splitCheckFile(t, path, "backup", "saved")
			case "link":
				if target, err := os.Readlink(path); err != nil || target != "missing" {
					t.Errorf("lost symbolic link: %v", err)
				}
			default:
				splitCheckFile(t, dir, file, "second.info")
			}
			if strings.Contains(calls(t, log), "keys export") {
				t.Error("exported before accounting for all files")
			}
			if _, err := os.Lstat(filepath.Join(dir, "keyring-file")); !os.IsNotExist(err) {
				t.Errorf("destination touched: %v", err)
			}
		})
	}
}

func TestSplitMigrationIndexReadback(t *testing.T) {
	const source = `if [ "$6" = test ] && [ "$3" = "` + address + `" ]
 then
  exit 1
 fi`
	const dest = `if [ "$6" = file ] && [ "$3" = "` + address + `" ]
 then
  echo "dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0"
  exit 0
 fi`
	const missing = `if [ "$6" = file ]
 then
  rm -f keyring-file/` + splitIndex + `
 fi`
	for _, tc := range []struct {
		name, script, file string
		code               int
	}{
		{"unreadable source index", source, "keyring-test/" + splitIndex, 2},
		{"wrong destination index", dest, "keyring-file/" + splitIndex, 1},
		{"missing destination index", missing, "keyring-file/" + splitIndex, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := splitIndexedRing(t, tc.script)
			splitFailureTwice(t, dir, tc.file, tc.code)
		})
	}
}

func TestSplitMigrationIndexSuccess(t *testing.T) {
	dir, log := splitIndexedRing(t, "")
	var out bytes.Buffer
	code := Migrate(dir, &out)
	const want = "verified=miner " + address + "\nremoved=keyring-test\nresult=migrated\nkeys=1\n"
	if code != 0 || out.String() != want {
		t.Fatal(code, out.String())
	}
	for _, backend := range []string{"test", "file"} {
		want := "keys show " + address + " -a --keyring-backend " + backend + " "
		if !strings.Contains(calls(t, log), want) {
			t.Errorf("index never opened on %s", backend)
		}
	}
	splitCheckFile(t, dir, "keyring-file/miner.info", "encrypted")
	splitCheckFile(t, dir, "keyring-file/"+splitIndex, "index")
	if _, err := os.Lstat(filepath.Join(dir, "keyring-test")); !os.IsNotExist(err) {
		t.Fatalf("source remains: %v", err)
	}
}

type splitOnVerification func()

func (stop splitOnVerification) Write(b []byte) (int, error) {
	if bytes.HasPrefix(b, []byte("verified=")) {
		stop()
	}
	return len(b), nil
}

func TestSplitMigrationInterrupted(t *testing.T) {
	if os.Args[len(os.Args)-1] == "split-stop-after-copy" {
		dir := os.Getenv("MINER_WORLD")
		if dir == "" || dir != os.Getenv("DENDRA_KEYRING_DIR") {
			t.Fatal("missing temporary keyring")
		}
		Migrate(dir, splitOnVerification(func() { os.Exit(73) }))
		t.Fatal("migration never reported the verified key")
	}
	dir, log := splitIndexedRing(t, "")
	t.Setenv("TMPDIR", t.TempDir())
	child := exec.Command(os.Args[0], "-test.run=^TestSplitMigrationInterrupted$", "split-stop-after-copy")
	child.Dir = dir
	output, err := child.CombinedOutput()
	if err == nil || child.ProcessState == nil || child.ProcessState.ExitCode() != 73 {
		t.Fatalf("interruption failed: %v %s", err, output)
	}
	before := calls(t, log)
	splitFailureTwice(t, dir, "keyring-file/"+splitIndex, 2)
	if calls(t, log) != before {
		t.Error("ran a key command against an interrupted copy")
	}
	splitCheckFile(t, dir, "keyring-file/miner.info", "encrypted")
	splitCheckFile(t, dir, "keyring-file/"+splitIndex, "index")
}

func TestSplitMigrationPartialDestination(t *testing.T) {
	for _, name := range []string{"keyhash", "saved.key"} {
		t.Run(name, func(t *testing.T) {
			dir, log := splitIndexedRing(t, "")
			if err := os.Mkdir(filepath.Join(dir, "keyring-file"), 0700); err != nil {
				t.Fatal(err)
			}
			file := "keyring-file/" + name
			splitPut(t, dir, file, "keep")
			splitFailureTwice(t, dir, file, 2)
			splitCheckFile(t, dir, file, "keep")
			if calls(t, log) != "" {
				t.Error("used an occupied destination")
			}
		})
	}
}

func TestSplitMigrationRecheck(t *testing.T) {
	for _, file := range []string{"keyring-test/late", "keyring-test/miner.info", "keyring-file/" + splitIndex} {
		t.Run(file, func(t *testing.T) {
			dir, _ := splitIndexedRing(t, "")
			var out bytes.Buffer
			change := splitOnVerification(func() { splitPut(t, dir, file, "changed") })
			code := Migrate(dir, io.MultiWriter(&out, change))
			if code == 0 || !strings.Contains(out.String(), file) || !strings.Contains(out.String(), "Back up") {
				t.Errorf("missing refusal for %q: %d %q", file, code, out.String())
			}
			splitCheckFile(t, dir, file, "changed")
			splitCheckFile(t, dir, "keyring-test/"+splitIndex, "miner.info")
			if file != "keyring-test/miner.info" {
				splitCheckFile(t, dir, "keyring-test/miner.info", "fixture")
			}
		})
	}
}

func TestSplitMigrationOnlyBackup(t *testing.T) {
	k := testKeyring(t)
	t.Setenv("DENDRA_KEYRING_DIR", k.Dir)
	splitPut(t, k.Dir, "pass", "fixture only\n")
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", filepath.Join(k.Dir, "pass"))
	const file = "keyring-test/saved.info.bak"
	splitPut(t, k.Dir, file, "saved")
	var out bytes.Buffer
	code := Migrate(k.Dir, &out)
	if code != 2 || !strings.Contains(out.String(), file) || !strings.Contains(out.String(), "Back up") {
		t.Errorf("missing guidance about the only backup: %d %q", code, out.String())
	}
	splitCheckFile(t, k.Dir, file, "saved")
}

func TestSplitMigrationInProgress(t *testing.T) {
	dir, log := splitIndexedRing(t, "")
	lock := flock.New(dir, flock.SetFlag(os.O_RDONLY))
	if ok, err := lock.TryLock(); err != nil || !ok {
		t.Fatalf("cannot hold the keyring directory lock: %v", err)
	}
	defer lock.Close()
	splitFailureTwice(t, dir, "keyring-test", 2)
	if calls(t, log) != "" {
		t.Error("ran a key command during another migration")
	}
}
