//go:build linux

package modelfetch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const downloadDir = ".dendra-downloads"

var errCorruptBlob = errors.New("corrupt model blob")
var errModelSpace = errors.New("insufficient model disk space")
var errBlobUnavailable = errors.New("model blob source unavailable")

type rangeSpaceError struct{ error }

func (e rangeSpaceError) Unwrap() error { return e.error }

func blobName(d descriptor) string {
	return strings.Replace(d.Digest, ":", "-", 1)
}

func (f *fetcher) partial(digest, origin string) string {
	key := sha256.Sum256([]byte(origin))
	return filepath.Join(f.store, downloadDir, fmt.Sprintf(".dendra-%s-%x.part", digest, key[:12]))
}

func (f *fetcher) fetchAll(ctx context.Context, repo string, m manifest) error {
	for _, d := range append([]descriptor{m.Config}, m.Layers...) {
		if err := f.fetchBlob(ctx, repo, d); err != nil {
			return err
		}
	}
	return nil
}

func (f *fetcher) fetchBlob(ctx context.Context, repo string, d descriptor) error {
	name := blobName(d)
	path := filepath.Join(f.store, "models/blobs", name)
	if err := verifyFile(ctx, path, d); err == nil {
		f.removePartials(d)
		fmt.Fprintf(f.log, "%s verified from the local store\n", name)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(f.log, "%s from the local store refused: %v\n", name, err)
		if errors.Is(err, errCorruptBlob) {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(f.log, "cannot remove %s from the local store: %v\n", name, err)
			}
		}
	}
	sources := f.sources()
	digest := strings.TrimPrefix(d.Digest, "sha256:")
	active := make(map[string]bool, len(sources))
	for _, origin := range sources {
		active[f.partial(digest, origin)] = true
	}
	var failures []error
	for _, origin := range sources {
		part := f.partial(digest, origin)
		attempt, cancel := f.sourceAttempt(ctx, origin)
		err := f.copyFromSource(ctx, attempt, origin, repo, path, part, d, active)
		if f.retrySource(attempt, origin, name, err) {
			err = f.copyFromSource(ctx, attempt, origin, repo, path, part, d, active)
		}
		cancel()
		if err == nil {
			f.removePartials(d)
			fmt.Fprintf(f.log, "%s verified from %s\n", name, sourceLabel(origin))
			return nil
		}
		failure := fmt.Errorf("%s from %s refused: %w", name, sourceLabel(origin), err)
		fmt.Fprintln(f.log, failure)
		failures = append(failures, failure)
		// Keep the source's resume point when its transfer budget expires.
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			delete(active, part)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("%s: every source failed: %w", name, errors.Join(failures...))
}

func (f *fetcher) copyFromSource(ctx, attempt context.Context, origin, repo, path, part string, d descriptor, active map[string]bool) error {
	if err := attempt.Err(); err != nil {
		return err
	}
	adopted := false
	if origin != "import" {
		var err error
		adopted, _, err = f.reclaimPartials(d, part, true, active)
		if err != nil {
			return err
		}
	}
	copy := func() error { return f.copyBlob(ctx, attempt, origin, repo, path, part, d) }
	err := copy()
	var rangeSpace rangeSpaceError
	if errors.Is(err, errModelSpace) && !errors.As(err, &rangeSpace) {
		moved, changed, reclaimErr := f.reclaimPartials(d, part, origin != "import", nil)
		if reclaimErr != nil {
			return errors.Join(err, reclaimErr)
		}
		if changed {
			adopted = adopted || moved
			err = copy()
		}
	}
	// A partial from another origin is only a candidate until it passes the full hash.
	if adopted && errors.Is(err, errCorruptBlob) {
		err = copy()
	}
	if errors.As(err, &rangeSpace) && attempt.Err() == nil {
		// The server answered with the whole file. Release the old blocks and measure again.
		if removeErr := os.Remove(part); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(err, removeErr)
		}
		return copy()
	}
	return err
}

func (f *fetcher) partials(d descriptor) ([]string, error) {
	digest := strings.TrimPrefix(d.Digest, "sha256:")
	dir := filepath.Join(f.store, downloadDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	prefix := ".dendra-" + digest + "-"
	var paths []string
	for _, entry := range entries {
		key, match := strings.CutPrefix(entry.Name(), prefix)
		if match && len(key) == 24+len(".part") && strings.HasSuffix(key, ".part") && !entry.IsDir() {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

func (f *fetcher) removePartials(d descriptor) {
	paths, err := f.partials(d)
	if err != nil {
		fmt.Fprintf(f.log, "cannot list partial files for %s: %v\n", blobName(d), err)
		return
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(f.log, "cannot remove partial %s: %v\n", filepath.Base(path), err)
		}
	}
}

// Reuse the longest available prefix. Under disk pressure, active sources can share their partials too.
func (f *fetcher) reclaimPartials(d descriptor, part string, resume bool, active map[string]bool) (adopted, changed bool, err error) {
	paths, err := f.partials(d)
	if err != nil {
		return false, false, err
	}
	best := part
	if resume {
		var longest int64
		for _, path := range paths {
			if path != part && active[path] {
				continue
			}
			info, err := os.Lstat(path)
			if err != nil {
				return false, false, err
			}
			if info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= d.Size &&
				(info.Size() > longest || (info.Size() == longest && path == part)) {
				best, longest = path, info.Size()
			}
		}
		if best != part {
			if err := os.Rename(best, part); err != nil {
				return false, false, err
			}
			adopted, changed = true, true
		}
	}
	for _, path := range paths {
		if active[path] || (resume && (path == part || path == best)) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return adopted, changed, err
		}
		changed = true
	}
	return adopted, changed, nil
}

func verifyFile(ctx context.Context, path string, d descriptor) error {
	f, err := regularOpen(path, syscall.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != d.Size {
		return fmt.Errorf("%w: size is %d bytes, expected %d", errCorruptBlob, st.Size(), d.Size)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(contextReader{ctx, f}, d.Size+1))
	if err != nil {
		return err
	}
	if n != d.Size || fmt.Sprintf("sha256:%x", h.Sum(nil)) != d.Digest {
		return fmt.Errorf("%w: digest does not match the release pin", errCorruptBlob)
	}
	return nil
}

func (f *fetcher) copyBlob(ctx, attempt context.Context, origin, repo, path, part string, d descriptor) (err error) {
	if err := attempt.Err(); err != nil {
		return err
	}
	file, err := regularOpen(part, syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return err
	}
	offset := st.Size()
	keep := offset > 0 && offset <= d.Size
	defer func() {
		if !keep {
			if removeErr := os.Remove(part); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("cannot remove partial file: %w", removeErr))
			}
		}
	}()
	if offset == d.Size {
		err := verifyFile(ctx, part, d)
		if err == nil {
			return os.Rename(part, path)
		}
		if !errors.Is(err, errCorruptBlob) {
			return err
		}
		fmt.Fprintf(f.log, "complete partial %s from %s refused: %v\n", blobName(d), sourceLabel(origin), err)
		keep = false
	}
	if !keep && offset != 0 {
		if err := file.Truncate(0); err != nil {
			return err
		}
		offset = 0
	}
	if origin == "import" {
		offset = 0
	}
	if err := f.space(part, d.Size-offset); err != nil {
		return err
	}
	input, start, err := f.blobInput(attempt, origin, repo, d, offset)
	if err != nil {
		return err
	}
	defer input.Close()
	if start != offset {
		if err := f.space(part, d.Size); err != nil {
			if errors.Is(err, errModelSpace) {
				return rangeSpaceError{err}
			}
			return err
		}
	}
	if err := file.Truncate(start); err != nil {
		return err
	}
	keep = start > 0
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return err
	}
	left := d.Size - start
	progress := transferProgress{
		Reader: contextReader{attempt, input}, log: f.log, origin: sourceLabel(origin), name: blobName(d),
		done: start, size: d.Size, every: f.progressEvery,
	}
	progress.report()
	n, err := io.Copy(file, io.LimitReader(&progress, left))
	keep = start+n > 0
	if err != nil {
		return err
	}
	if n != left {
		return fmt.Errorf("truncated file: read %d of %d bytes: %w", n, left, errInterruptedSource)
	}
	var extra [1]byte
	nExtra, readErr := io.ReadFull(contextReader{attempt, input}, extra[:])
	if nExtra > 0 {
		keep = false
		return errors.New("file exceeds the expected size")
	}
	if readErr != io.EOF {
		return fmt.Errorf("cannot read end of file: %w", readErr)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := verifyFile(ctx, part, d); err != nil {
		keep = !errors.Is(err, errCorruptBlob)
		return err
	}
	return os.Rename(part, path)
}

type transferProgress struct {
	io.Reader
	log          io.Writer
	origin, name string
	done, size   int64
	every        time.Duration
	last         time.Time
}

func (p *transferProgress) Read(buf []byte) (int, error) {
	n, err := p.Reader.Read(buf)
	p.done += int64(n)
	if n > 0 && time.Since(p.last) >= p.every {
		p.report()
	}
	return n, err
}

func (p *transferProgress) report() {
	fmt.Fprintf(p.log, "%s from %s: %d of %d bytes\n", p.name, p.origin, p.done, p.size)
	p.last = time.Now()
}

// The installer reads this reserve from the release source.
const modelDiskReserveGiB = 20

func (f *fetcher) space(path string, remaining int64) error {
	dir := filepath.Dir(path)
	available, err := f.free(dir)
	if err != nil {
		return fmt.Errorf("cannot check free disk space: %w", err)
	}
	if remaining <= 0 || remaining > fileCap {
		return fmt.Errorf("invalid model download size: %d bytes", remaining)
	}
	needed := uint64(remaining) + f.diskReserve
	if needed > available {
		location := "the model store filesystem"
		if f.volume != "" {
			location = "Docker volume " + f.volume
		}
		return fmt.Errorf("%w: need %d bytes of free disk space, have %d. The required space includes %d bytes for the local node. Free space on the disk that holds %s, then run "+hostcmd.Reinstall("--yes")+" to download again",
			errModelSpace, needed, available, f.diskReserve, location)
	}
	return nil
}

func (f *fetcher) blobInput(ctx context.Context, origin, repo string, d descriptor, offset int64) (io.ReadCloser, int64, error) {
	if origin == "import" {
		file, err := openImport(f.importDir, filepath.Join("models/blobs", blobName(d)))
		return file, 0, err
	}
	var byteRange string
	if offset > 0 {
		byteRange = fmt.Sprintf("bytes=%d-", offset)
	}
	resp, err := f.request(ctx, origin+"/v2/"+repo+"/blobs/"+d.Digest, byteRange, "")
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errBlobUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		offset = 0
	case resp.StatusCode == http.StatusPartialContent && offset > 0 &&
		resp.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", offset, d.Size-1, d.Size):
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone || resp.StatusCode >= 500:
		resp.Body.Close()
		return nil, 0, fmt.Errorf("%w: %w", errBlobUnavailable, sourceHTTPError(resp.StatusCode, "HTTP status 200 or a matching 206 range"))
	default:
		resp.Body.Close()
		return nil, 0, fmt.Errorf("unexpected HTTP response or range (status %d)", resp.StatusCode)
	}
	left := d.Size - offset
	if resp.ContentLength >= 0 && resp.ContentLength != left {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("source reports %d bytes, expected %d", resp.ContentLength, left)
	}
	return resp.Body, offset, nil
}
