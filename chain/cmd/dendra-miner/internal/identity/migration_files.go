package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

type migrationKey struct {
	name, address, index string
}

type fileDigests map[string][sha256.Size]byte

func migrationProblem(k *Keyring, name string) error {
	file := filepath.Join(backendDir(k.Backend), name)
	return fmt.Errorf("cannot verify %q. Back up both keyrings. Restore missing records or "+
		"move unrelated files to a safe place before retrying", file)
}

func migrationEntries(k *Keyring) ([]os.DirEntry, error) {
	dir := filepath.Join(k.Dir, backendDir(k.Backend))
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !info.IsDir() {
		return nil, migrationProblem(k, "")
	}
	rows, err := os.ReadDir(dir)
	if err != nil {
		return nil, migrationProblem(k, "")
	}
	return rows, nil
}

// An existing copy may be the only usable one after an interruption.
func checkMigrationTarget(dst *Keyring) error {
	rows, err := migrationEntries(dst)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	file := filepath.Join(backendDir(dst.Backend), rows[0].Name())
	return fmt.Errorf("possible interrupted migration at %q. Back up both keyrings and verify their addresses "+
		"before retrying with an empty destination", file)
}

func fileDigest(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	copy(sum[:], h.Sum(nil))
	return sum, err
}

// Include all entries, even ones the SDK would ignore when listing keys.
func migrationFiles(k *Keyring) (fileDigests, error) {
	rows, err := migrationEntries(k)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(k.Dir, backendDir(k.Backend))
	files := make(fileDigests, len(rows))
	for _, row := range rows {
		name := row.Name()
		record := strings.HasSuffix(name, ".info") || strings.HasSuffix(name, ".address")
		hash := k.Backend == BackendFile && name == "keyhash"
		if !row.Type().IsRegular() || !(record || hash) {
			return nil, migrationProblem(k, name)
		}
		sum, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			return nil, migrationProblem(k, name)
		}
		files[name] = sum
	}
	return files, nil
}

func migrationKeys(src *Keyring, files fileDigests) ([]migrationKey, error) {
	var keys []migrationKey
	for _, file := range slices.Sorted(maps.Keys(files)) {
		name, ok := strings.CutSuffix(file, ".info")
		if !ok {
			continue
		}
		// The SDK treats names ending in "info" as full record paths.
		if name == "" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, "info") || strings.Contains(name, "%") {
			return nil, migrationProblem(src, file)
		}
		state, addr := src.ReadKey(name)
		prefix, raw, err := bech32.DecodeAndConvert(addr)
		if state != KeyPresent || err != nil || prefix != "dendra" || len(raw) == 0 {
			return nil, migrationProblem(src, file)
		}
		keys = append(keys, migrationKey{name: name, address: addr, index: hex.EncodeToString(raw) + ".address"})
	}
	if len(keys) == 0 {
		return nil, migrationProblem(src, "")
	}
	return keys, checkIndexes(src, files, keys)
}

// The CLI resolves names first. A record named like an address would mask a broken index.
func checkIndexes(k *Keyring, files fileDigests, keys []migrationKey) error {
	indexes := make(map[string]string, len(keys))
	for _, key := range keys {
		indexes[key.index] = key.address
	}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(file, ".address") {
			continue
		}
		addr, ok := indexes[file]
		if !ok {
			return migrationProblem(k, file)
		}
		if _, shadowed := files[addr+".info"]; shadowed {
			return fmt.Errorf("address lookup for %q is ambiguous. %w", file, migrationProblem(k, addr+".info"))
		}
		if state, got := k.ReadKey(addr); state != KeyPresent || got != addr {
			return migrationProblem(k, file)
		}
	}
	return nil
}

func checkUnchanged(k *Keyring, before fileDigests) error {
	now, err := migrationFiles(k)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(now)) {
		if sum, ok := before[name]; !ok || sum != now[name] {
			return migrationProblem(k, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if _, ok := now[name]; !ok {
			return migrationProblem(k, name)
		}
	}
	return nil
}

// Remove only known files. A new entry must survive even if it appears after the last check.
func removeMigrationFiles(k *Keyring, files fileDigests) error {
	dir := filepath.Join(k.Dir, backendDir(k.Backend))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}

// Do not roll back an unrelated file or a copy that changed during verification.
func rollbackMigration(dst *Keyring, keys []migrationKey, copied fileDigests) bool {
	files, err := migrationFiles(dst)
	if err != nil {
		return false
	}
	known := map[string]bool{"keyhash": true}
	for _, key := range keys {
		known[key.name+".info"] = true
		known[key.index] = true
	}
	for name, sum := range files {
		if !known[name] || copied != nil && sum != copied[name] {
			return false
		}
	}
	return removeMigrationFiles(dst, files) == nil
}
