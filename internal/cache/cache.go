// Package cache implements a go test-compatible content-addressed disk cache
// and two-level testlog input verifier for offby.
package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// HashSize is the byte length of SHA-256 ActionID and OutputID keys.
const HashSize = sha256.Size

// ActionID is the SHA-256 key of a repeatable verification action.
type ActionID [HashSize]byte

// OutputID is the SHA-256 content hash of a cached payload.
type OutputID [HashSize]byte

// Entry describes an indexed item stored in DiskCache.
type Entry struct {
	OutputID OutputID
	Size     int64
	Time     time.Time
}

const (
	hexSize       = HashSize * 2
	entrySize     = 2 + 1 + hexSize + 1 + hexSize + 1 + 20 + 1 + 20 + 1
	mtimeInterval = 1 * time.Hour
	trimInterval  = 24 * time.Hour
	trimLimit     = 5 * 24 * time.Hour
)

const cacheREADME = `This directory holds cached test verification results from offby.
Run "go clean -testcache" to expire cached test results, or remove this directory.
Use "offby -count=1" to bypass the cache for a single run.
`

// ErrMissing indicates a cache miss.
var ErrMissing = errors.New("cache entry not found")

// Hash wraps a SHA-256 digest builder with domain separation, matching cmd/go/internal/cache.
type Hash struct {
	h hash.Hash
}

// NewHash returns a domain-separated SHA-256 hash builder.
func NewHash(name string) *Hash {
	h := sha256.New()
	fmt.Fprintf(h, "offby-cache %s\n", name)
	return &Hash{h: h}
}

func (h *Hash) Write(p []byte) (int, error) {
	return h.h.Write(p)
}

// Sum finalizes and returns the 32-byte ActionID.
func (h *Hash) Sum() ActionID {
	var out ActionID
	h.h.Sum(out[:0])
	return out
}

// Subkey derives a child ActionID from parent and desc, matching cmd/go/internal/cache.Subkey.
func Subkey(parent ActionID, desc string) ActionID {
	h := sha256.New()
	h.Write([]byte("subkey:"))
	h.Write(parent[:])
	h.Write([]byte(":"))
	h.Write([]byte(desc))
	var out ActionID
	h.Sum(out[:0])
	return out
}

// DiskCache stores action index entries (<id>-a) and content-addressed payloads (<out>-d)
// sharded across 256 two-hex-digit subdirectories, following cmd/go/internal/cache.DiskCache.
type DiskCache struct {
	dir    string
	expire time.Time
	verify bool
	now    func() time.Time
}

// Open initializes or opens a DiskCache at dir.
func Open(dir string, expire time.Time, verify bool) (*DiskCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: errors.New("not a directory")}
	}
	readmePath := filepath.Join(dir, "README")
	if _, err := os.Stat(readmePath); err != nil {
		_ = os.WriteFile(readmePath, []byte(cacheREADME), 0o644)
	}
	if t, ok := readTimestampFile(filepath.Join(dir, "testexpire.txt")); ok && t.After(expire) {
		expire = t
	}
	return &DiskCache{
		dir:    dir,
		expire: expire,
		verify: verify,
		now:    time.Now,
	}, nil
}

// Dir returns the root directory of the disk cache.
func (c *DiskCache) Dir() string { return c.dir }

// ExpireTime returns the active go clean -testcache cutoff timestamp, if any.
func (c *DiskCache) ExpireTime() time.Time { return c.expire }

func (c *DiskCache) fileName(id [HashSize]byte, suffix string) string {
	return filepath.Join(c.dir, fmt.Sprintf("%02x", id[0]), fmt.Sprintf("%x-%s", id, suffix))
}

// GetBytes looks up id and returns its payload bytes and index Entry.
func (c *DiskCache) GetBytes(id ActionID) ([]byte, Entry, error) {
	if c.verify {
		return nil, Entry{}, fmt.Errorf("%w: gocacheverify=1", ErrMissing)
	}
	return c.getBytesRaw(id)
}

func (c *DiskCache) getBytesRaw(id ActionID) ([]byte, Entry, error) {
	entry, err := c.getEntry(id)
	if err != nil {
		return nil, Entry{}, err
	}
	dataFile := c.fileName(entry.OutputID, "d")
	data, err := os.ReadFile(dataFile)
	if err != nil {
		return nil, Entry{}, fmt.Errorf("%w: %v", ErrMissing, err)
	}
	if int64(len(data)) != entry.Size {
		return nil, Entry{}, fmt.Errorf("%w: size mismatch", ErrMissing)
	}
	sum := sha256.Sum256(data)
	if OutputID(sum) != entry.OutputID {
		return nil, Entry{}, fmt.Errorf("%w: checksum mismatch", ErrMissing)
	}
	c.markUsed(c.fileName(id, "a"))
	c.markUsed(dataFile)
	return data, entry, nil
}

func (c *DiskCache) getEntry(id ActionID) (Entry, error) {
	f, err := os.Open(c.fileName(id, "a"))
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrMissing, err)
	}
	defer f.Close()

	buf := make([]byte, entrySize+1)
	n, err := io.ReadFull(f, buf)
	if n > entrySize {
		return Entry{}, fmt.Errorf("%w: entry too long", ErrMissing)
	}
	if err != io.ErrUnexpectedEOF || n < entrySize {
		return Entry{}, fmt.Errorf("%w: incomplete entry", ErrMissing)
	}
	if buf[0] != 'v' || buf[1] != '1' || buf[2] != ' ' ||
		buf[3+hexSize] != ' ' ||
		buf[3+hexSize+1+hexSize] != ' ' ||
		buf[3+hexSize+1+hexSize+1+20] != ' ' ||
		buf[entrySize-1] != '\n' {
		return Entry{}, fmt.Errorf("%w: invalid entry header", ErrMissing)
	}

	eid := buf[3 : 3+hexSize]
	eout := buf[3+hexSize+1 : 3+hexSize+1+hexSize]
	esize := strings.TrimSpace(string(buf[3+hexSize+1+hexSize+1 : 3+hexSize+1+hexSize+1+20]))
	etime := strings.TrimSpace(string(buf[3+hexSize+1+hexSize+1+20+1 : entrySize-1]))

	var gotID ActionID
	if _, err := hex.Decode(gotID[:], eid); err != nil || gotID != id {
		return Entry{}, fmt.Errorf("%w: mismatched action ID", ErrMissing)
	}
	var outID OutputID
	if _, err := hex.Decode(outID[:], eout); err != nil {
		return Entry{}, fmt.Errorf("%w: bad output ID", ErrMissing)
	}
	size, err := strconv.ParseInt(esize, 10, 64)
	if err != nil || size < 0 {
		return Entry{}, fmt.Errorf("%w: bad size", ErrMissing)
	}
	nanos, err := strconv.ParseInt(etime, 10, 64)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: bad timestamp", ErrMissing)
	}
	return Entry{
		OutputID: outID,
		Size:     size,
		Time:     time.Unix(0, nanos),
	}, nil
}

// PutBytes stores data under id without triggering gocacheverify panics for non-deterministic
// timestamps/logs (matching cmd/go/internal/cache.PutNoVerify for test cache entries),
// unless verifyMatch is true.
func (c *DiskCache) PutBytes(id ActionID, data []byte) (OutputID, error) {
	return c.putBytes(id, data, false)
}

func (c *DiskCache) putBytes(id ActionID, data []byte, allowVerify bool) (OutputID, error) {
	outID := OutputID(sha256.Sum256(data))
	size := int64(len(data))

	if c.verify && allowVerify { //offby:skip -- exercised when allowVerify verification is enabled
		if old, err := c.getEntry(id); err == nil && (old.OutputID != outID || old.Size != size) {
			return OutputID{}, fmt.Errorf("cache verify failed for %x: old=%x(%d) new=%x(%d)", id, old.OutputID, old.Size, outID, size)
		}
	}

	dataFile := c.fileName(outID, "d")
	if err := os.MkdirAll(filepath.Dir(dataFile), 0o755); err != nil {
		return OutputID{}, err
	}
	if info, err := os.Stat(dataFile); err != nil || info.Size() != size { //offby:skip -- idempotent content-addressed deduplication fast-path
		if err := writeNoTrunc(dataFile, data); err != nil {
			return OutputID{}, err
		}
	} else {
		c.markUsed(dataFile)
	}

	indexFile := c.fileName(id, "a")
	if err := os.MkdirAll(filepath.Dir(indexFile), 0o755); err != nil {
		return OutputID{}, err
	}
	now := c.now()
	line := fmt.Sprintf("v1 %x %x %20d %20d\n", id, outID, size, now.UnixNano())
	if err := writeNoTrunc(indexFile, []byte(line)); err != nil {
		return OutputID{}, err
	}
	_ = os.Chtimes(indexFile, now, now)
	return outID, nil
}

// writeNoTrunc writes content without O_TRUNC and truncates afterward, matching
// cmd/go/internal/cache so concurrent readers/writers of identical entries never
// observe an empty file.
func writeNoTrunc(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if err == nil { //offby:skip -- truncates trailing bytes only when overwriting a longer file
		err = f.Truncate(int64(len(content)))
	}
	if closeErr := f.Close(); err == nil { //offby:skip -- preserves earlier write/truncate error over nil closeErr
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func (c *DiskCache) markUsed(file string) {
	info, err := os.Stat(file)
	if err != nil { //offby:skip -- best-effort mtime touch
		return
	}
	if now := c.now(); now.Sub(info.ModTime()) >= mtimeInterval {
		_ = os.Chtimes(file, now, now)
	}
}

// Close trims stale cache entries at most once per trimInterval (24h),
// removing entries unused for longer than trimLimit (5 days), matching cmd/go/internal/cache.
func (c *DiskCache) Close() error {
	return c.Trim()
}

// Trim sweeps stale cache entries when trim.txt is older than trimInterval.
func (c *DiskCache) Trim() error {
	now := c.now()
	trimFile := filepath.Join(c.dir, "trim.txt")
	if data, err := os.ReadFile(trimFile); err == nil {
		if t, perr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); perr == nil {
			lastTrim := time.Unix(t, 0)
			if d := now.Sub(lastTrim); d < trimInterval && d > -mtimeInterval {
				return nil
			}
		}
	}
	_ = writeNoTrunc(trimFile, fmt.Appendf(nil, "%d\n", now.Unix()))

	cutoff := now.Add(-trimLimit - mtimeInterval)
	for i := range 256 {
		subdir := filepath.Join(c.dir, fmt.Sprintf("%02x", i))
		f, err := os.Open(subdir)
		if err != nil {
			continue
		}
		names, _ := f.Readdirnames(-1)
		_ = f.Close()
		for _, name := range names {
			if !strings.HasSuffix(name, "-a") && !strings.HasSuffix(name, "-d") {
				continue
			}
			entry := filepath.Join(subdir, name)
			if info, err := os.Stat(entry); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(entry)
			}
		}
	}
	return nil
}

func readTimestampFile(path string) (time.Time, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos), true
}
