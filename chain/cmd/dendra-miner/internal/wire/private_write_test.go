package wire

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestConcurrentPrivateWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot")
	// An unrelated entry with the old fixed name must survive both writers.
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	first := bytes.Repeat([]byte("first"), 4096)
	second := bytes.Repeat([]byte("second"), 4096)
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, data := range [][]byte{first, second} {
		go func() { <-start; done <- PrivateWrite(path, data) }()
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Errorf("concurrent publication failed: %v", err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || (!bytes.Equal(raw, first) && !bytes.Equal(raw, second)) {
		t.Fatal("incomplete snapshot")
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("snapshot permissions changed")
	}
	if st, err := os.Stat(path + ".tmp"); err != nil || !st.IsDir() {
		t.Fatal("shared temporary name was touched")
	}
}
