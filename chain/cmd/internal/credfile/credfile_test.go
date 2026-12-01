package credfile

// A secret read from a file (G77): on the mainnet host a service's key or token is a file mounted as a secret, never an
// environment variable that `docker inspect` shows. Whatever is wrong with the file is a refusal, and no refusal ever
// prints what the file holds or the path it was read from.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const sample = "0123456789abcdef0123456789abcdef0123456789abcdef"

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSecretIsRead(t *testing.T) {
	for name, content := range map[string]string{
		"bare":                 sample,
		"final newline":        sample + "\n",
		"final carriage break": sample + "\r\n",
		"the lowest and the highest printable bytes": "!~" + sample + "~!",
	} {
		t.Run(name, func(t *testing.T) {
			got, set, err := Read(envOf(map[string]string{"DENDRA_X_FILE": write(t, content)}), "DENDRA_X")
			if err != nil || !set || got != strings.TrimSpace(content) {
				t.Fatalf("got=%q set=%v err=%v", got, set, err)
			}
		})
	}
	// Without the file variable nothing is read and nothing is said: the caller keeps the environment's value.
	got, set, err := Read(envOf(map[string]string{"DENDRA_X": "from-env"}), "DENDRA_X")
	if err != nil || set || got != "" {
		t.Fatalf("got=%q set=%v err=%v", got, set, err)
	}
}

func TestSecretRefusals(t *testing.T) {
	big := strings.Repeat("a", MaxBytes+1)
	missing := filepath.Join(t.TempDir(), "absent")
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"both the value and the file", map[string]string{"DENDRA_X": sample, "DENDRA_X_FILE": write(t, sample)}, "both set"},
		{"a missing file", map[string]string{"DENDRA_X_FILE": missing}, "cannot be read"},
		{"a directory", map[string]string{"DENDRA_X_FILE": t.TempDir()}, "not a regular file"},
		{"a device that never ends", map[string]string{"DENDRA_X_FILE": "/dev/zero"}, "not a regular file"},
		{"a lone carriage return", map[string]string{"DENDRA_X_FILE": write(t, "\r")}, "empty"},
		{"two carriage returns", map[string]string{"DENDRA_X_FILE": write(t, "\r\r")}, "one line"},
		{"an empty file", map[string]string{"DENDRA_X_FILE": write(t, "\n")}, "empty"},
		{"two lines", map[string]string{"DENDRA_X_FILE": write(t, sample+"\n"+sample+"\n")}, "one line"},
		{"a space inside", map[string]string{"DENDRA_X_FILE": write(t, sample[:8]+" "+sample[8:])}, "one line"},
		{"a leading space", map[string]string{"DENDRA_X_FILE": write(t, " "+sample)}, "one line"},
		{"a file too large", map[string]string{"DENDRA_X_FILE": write(t, big)}, "larger than"},
		{"a byte order mark", map[string]string{"DENDRA_X_FILE": write(t, ""+string(rune(0xFEFF))+""+sample)}, "printable ASCII"},
		{"a no-break space inside", map[string]string{"DENDRA_X_FILE": write(t, sample[:8]+""+string(rune(0xA0))+""+sample[8:])}, "printable ASCII"},
		{"a DEL", map[string]string{"DENDRA_X_FILE": write(t, sample+"\x7f")}, "printable ASCII"},
		{"a byte 0xff", map[string]string{"DENDRA_X_FILE": write(t, sample+"\xff")}, "printable ASCII"},
		{"a next line character", map[string]string{"DENDRA_X_FILE": write(t, sample+"\u0085")}, "printable ASCII"},
		{"the secret written where its path belongs", map[string]string{"DENDRA_X_FILE": sample}, "cannot be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, set, err := Read(envOf(c.env), "DENDRA_X")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err=%v, want it to say %q", err, c.want)
			}
			if got != "" || set {
				t.Fatalf("a refused read kept a value: %q %v", got, set)
			}
			// The refusal names the variable, never what the file holds, never the path the variable holds.
			msg := err.Error()
			if !strings.Contains(msg, "DENDRA_X_FILE") {
				t.Fatalf("the refusal does not name the variable: %q", msg)
			}
			if strings.Contains(msg, sample[:16]) || strings.Contains(msg, big[:64]) {
				t.Fatalf("the refusal prints the file's content: %q", msg)
			}
			if p := c.env["DENDRA_X_FILE"]; p != "" && p != sample && strings.Contains(msg, p) {
				t.Fatalf("the refusal prints the path: %q", msg)
			}
		})
	}
}

// The bound is on what is read, not on what the file says it holds: a file larger than the bound is refused after at
// most MaxBytes+1 bytes are read, whatever its length.
func TestSecretFileExactlyAtTheBound(t *testing.T) {
	at := strings.Repeat("a", MaxBytes)
	got, set, err := Read(envOf(map[string]string{"DENDRA_X_FILE": write(t, at)}), "DENDRA_X")
	if err != nil || !set || got != at {
		t.Fatalf("a secret of exactly %d bytes: set=%v err=%v", MaxBytes, set, err)
	}
	if _, _, err = Read(envOf(map[string]string{"DENDRA_X_FILE": write(t, at+"a")}), "DENDRA_X"); err == nil {
		t.Fatalf("a secret of %d bytes was accepted", MaxBytes+1)
	}
}

// A FIFO with no writer blocks a plain open for ever: the start would hang instead of refusing.
func TestFifoIsRefusedNotWaitedFor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Skipf("no FIFO here: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := Read(envOf(map[string]string{"DENDRA_X_FILE": path}), "DENDRA_X")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read waits on a FIFO")
	}
}

// fakeFile is a regular file that never ends: it hands out 'a' until limit bytes were asked, then fails, so a read
// that is not bounded by MaxBytes stops here, with a count that shows it, instead of filling the memory.
type fakeFile struct {
	info  os.FileInfo
	asked int
	limit int
	err   error
}

func (f *fakeFile) Read(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	if f.asked >= f.limit {
		return 0, errors.New("ran past the limit of the test")
	}
	n := len(p)
	if f.asked+n > f.limit {
		n = f.limit - f.asked
	}
	for i := 0; i < n; i++ {
		p[i] = 'a'
	}
	f.asked += n
	return n, nil
}
func (f *fakeFile) Close() error               { return nil }
func (f *fakeFile) Stat() (os.FileInfo, error) { return f.info, nil }

func withFake(t *testing.T, f *fakeFile) {
	t.Helper()
	real, err := os.Stat(write(t, "x"))
	if err != nil {
		t.Fatal(err)
	}
	f.info = real
	saved := open
	open = func(string) (file, error) { return f, nil }
	t.Cleanup(func() { open = saved })
}

func TestReadStopsAtTheBound(t *testing.T) {
	f := &fakeFile{limit: 1 << 20}
	withFake(t, f)
	_, _, err := Read(envOf(map[string]string{"DENDRA_X_FILE": "/fake"}), "DENDRA_X")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err=%v", err)
	}
	if f.asked > MaxBytes+1 {
		t.Fatalf("%d bytes were read from a file that never ends: the bound is MaxBytes+1 = %d", f.asked, MaxBytes+1)
	}
}

func TestReadFailureIsNamedWithoutThePath(t *testing.T) {
	f := &fakeFile{err: os.ErrPermission}
	withFake(t, f)
	_, _, err := Read(envOf(map[string]string{"DENDRA_X_FILE": "/fake/path"}), "DENDRA_X")
	if err == nil || !strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "/fake/path") {
		t.Fatalf("err=%v", err)
	}
}
