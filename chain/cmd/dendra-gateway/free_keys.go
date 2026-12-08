package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	freeKeyPrefix   = "sk-dendra-"
	freeKeyTTL      = 90 * 24 * time.Hour
	freeKeySealSize = 32
	// The first four characters are the kind of counter an older gateway reads, so it keeps serving
	// from a ledger this one wrote.
	freeKeyUsagePrefix = "tok:key:"
	maxFreeKeyUsage    = 20_000
)

func readFreeKeySeal(path string) ([]byte, error) {
	f, err := openFreeKeySeal(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != freeKeySealSize ||
		info.Mode().Perm()&0400 == 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("the seal must be a private, readable 32-byte regular file")
	}
	seal, err := io.ReadAll(io.LimitReader(f, freeKeySealSize+1))
	if err == nil && len(seal) != freeKeySealSize {
		err = errors.New("the seal size changed while reading it")
	}
	return seal, err
}

// Keep this file with the quota volume. Deleting it revokes all free API keys.
func prepareFreeKeySeal(c *config) (string, error) {
	if c.quotaFile == "" {
		return "", errors.New("free API keys require a persistent quota")
	}
	path := c.env("DENDRA_FREE_KEY_SEAL_FILE")
	if path == "" {
		path = filepath.Join(filepath.Dir(c.quotaFile), "free-key.seal")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	quotaDir, err := filepath.EvalSymlinks(filepath.Dir(c.quotaFile))
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(filepath.Join(dir, filepath.Base(path)))
	if err != nil {
		return "", err
	}
	quota, err := filepath.Abs(filepath.Join(quotaDir, filepath.Base(c.quotaFile)))
	if err != nil {
		return "", err
	}
	if path == quota || path == quota+".tmp" || path == quota+".lock" {
		return "", errors.New("the free API key seal needs its own file")
	}
	if _, err := readFreeKeySeal(path); errors.Is(err, os.ErrNotExist) {
		if err := createFreeKeySeal(path); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	// Either start may have published the file. Sync the directory before either issues keys.
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return "", err
	}
	return path, nil
}

func createFreeKeySeal(path string) error {
	seal := make([]byte, freeKeySealSize)
	if _, err := rand.Read(seal); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".free-key-seal-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(seal)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// A hard link publishes the complete file without replacing a concurrent winner.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	_, err = readFreeKeySeal(path)
	return err
}

func freeKeyMAC(seal []byte, id, expiry string) string {
	mac := hmac.New(sha256.New, seal)
	mac.Write([]byte("dendra/free-key/v1|" + id + "|" + expiry))
	return hex.EncodeToString(mac.Sum(nil))
}

func mintFreeKey(seal []byte, now time.Time) (string, time.Time, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", time.Time{}, err
	}
	id := hex.EncodeToString(random[:])
	exp := now.Add(freeKeyTTL).Unix()
	expiry := strconv.FormatInt(exp, 10)
	return freeKeyPrefix + id + "." + expiry + "." + freeKeyMAC(seal, id, expiry), time.Unix(exp, 0).UTC(), nil
}

func (g *gateway) checkFreeKey(key string) (string, bool) {
	if g.freeKeySeal == "" || g.trial == nil || len(key) > 128 {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(key, freeKeyPrefix), ".")
	if len(parts) != 3 || !reHex32.MatchString(parts[0]) || !reDigits.MatchString(parts[1]) || len(parts[2]) != 64 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || exp <= g.trial.now().Unix() {
		return "", false
	}
	seal, err := readFreeKeySeal(g.freeKeySeal)
	if err != nil || !hmac.Equal([]byte(parts[2]), []byte(freeKeyMAC(seal, parts[0], parts[1]))) {
		return "", false
	}
	return freeKeyUsagePrefix + g.quota.privateKey(parts[0]), true
}
