package cache

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiskCachePutGetAndTrim(t *testing.T) {
	dir := t.TempDir()
	baseNow := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	c, err := Open(dir, time.Time{}, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c.now = func() time.Time { return baseNow }

	if c.Dir() != dir {
		t.Fatalf("Dir() = %q, want %q", c.Dir(), dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "README")); err != nil {
		t.Errorf("expected README in cache dir: %v", err)
	}

	id := NewHash("unit").Sum()
	if _, _, err := c.GetBytes(id); !errors.Is(err, ErrMissing) {
		t.Fatalf("expected ErrMissing before PutBytes, got %v", err)
	}

	payload := []byte("verified payload\n")
	outID, err := c.PutBytes(id, payload)
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}

	got, entry, err := c.GetBytes(id)
	if err != nil {
		t.Fatalf("GetBytes: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("payload = %q, want %q", got, payload)
	}
	if entry.OutputID != outID || entry.Size != int64(len(payload)) || !entry.Time.Equal(baseNow) {
		t.Errorf("unexpected entry metadata: %+v", entry)
	}

	// Empty 0-byte payload exercises size == 0 boundary; negative size in corrupted index fails.
	emptyID := Subkey(id, "empty")
	if _, err := c.PutBytes(emptyID, []byte{}); err != nil {
		t.Fatalf("PutBytes empty: %v", err)
	}
	if emptyData, emptyEntry, err := c.GetBytes(emptyID); err != nil || len(emptyData) != 0 || emptyEntry.Size != 0 {
		t.Fatalf("GetBytes empty = (%q, %+v, %v)", emptyData, emptyEntry, err)
	}
	corruptID := Subkey(id, "negsize")
	if _, err := c.PutBytes(corruptID, []byte("x")); err != nil {
		t.Fatal(err)
	}
	negLine := fmt.Sprintf("v1 %x %x %20d %20d\n", corruptID, outID, -1, baseNow.UnixNano())
	if err := os.WriteFile(c.fileName(corruptID, "a"), []byte(negLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetBytes(corruptID); !errors.Is(err, ErrMissing) {
		t.Errorf("expected ErrMissing on negative size entry, got %v", err)
	}

	// Verify markUsed boundary: < mtimeInterval leaves mtime untouched; >= mtimeInterval updates to now.
	preTouch := baseNow.Add(-mtimeInterval + time.Second)
	_ = os.Chtimes(c.fileName(id, "a"), preTouch, preTouch)
	if _, _, err := c.GetBytes(id); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(c.fileName(id, "a")); err != nil || !info.ModTime().Equal(preTouch) {
		t.Errorf("markUsed below mtimeInterval should not touch mtime: got %v, want %v", info.ModTime(), preTouch)
	}
	atTouch := baseNow.Add(-mtimeInterval)
	_ = os.Chtimes(c.fileName(id, "a"), atTouch, atTouch)
	if _, _, err := c.GetBytes(id); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(c.fileName(id, "a")); err != nil || !info.ModTime().Equal(baseNow) {
		t.Errorf("markUsed at exact mtimeInterval should update mtime to baseNow: got %v, want %v", info.ModTime(), baseNow)
	}

	// Verifymode forces GetBytes to miss.
	vc, err := Open(dir, time.Time{}, true)
	if err != nil {
		t.Fatalf("Open verify: %v", err)
	}
	if _, _, err := vc.GetBytes(id); !errors.Is(err, ErrMissing) {
		t.Errorf("verify mode GetBytes must miss, got %v", err)
	}

	// Advance past trimInterval + trimLimit + mtimeInterval and ensure stale entries are trimmed.
	staleID := Subkey(id, "stale")
	if _, err := c.PutBytes(staleID, []byte("old")); err != nil {
		t.Fatal(err)
	}
	oldTime := baseNow.Add(-trimLimit - 2*mtimeInterval)
	_ = os.Chtimes(c.fileName(staleID, "a"), oldTime, oldTime)

	// When trim.txt is recent (within trimInterval and >= -mtimeInterval), Trim skips sweeping.
	if err := os.WriteFile(filepath.Join(dir, "trim.txt"), fmt.Appendf(nil, "%d\n", baseNow.Unix()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Trim(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetBytes(staleID); err != nil {
		t.Fatalf("recent trim.txt should skip sweeping stale entry: %v", err)
	}
	_ = os.Chtimes(c.fileName(staleID, "a"), oldTime, oldTime)

	// Exact trimInterval boundary (d == trimInterval) and future clock skew (d == -mtimeInterval) trigger sweep.
	if err := os.WriteFile(filepath.Join(dir, "trim.txt"), fmt.Appendf(nil, "%d\n", baseNow.Add(-trimInterval).Unix()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fresh entry must survive Trim.
	freshTime := baseNow
	_ = os.Chtimes(c.fileName(id, "a"), freshTime, freshTime)
	_ = os.Chtimes(c.fileName(outID, "d"), freshTime, freshTime)

	if err := c.Close(); err != nil {
		t.Fatalf("Close/Trim: %v", err)
	}
	if _, _, err := c.GetBytes(staleID); !errors.Is(err, ErrMissing) {
		t.Errorf("expected stale entry to be trimmed, got %v", err)
	}
	if _, _, err := c.GetBytes(id); err != nil {
		t.Errorf("expected fresh entry to survive trim, got %v", err)
	}

	// Future clock skew beyond mtimeInterval (d == -mtimeInterval) also forces re-trim rather than sticking forever.
	staleFutureID := Subkey(id, "staleFuture")
	if _, err := c.PutBytes(staleFutureID, []byte("old2")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(c.fileName(staleFutureID, "a"), oldTime, oldTime)
	if err := os.WriteFile(filepath.Join(dir, "trim.txt"), fmt.Appendf(nil, "%d\n", baseNow.Add(mtimeInterval).Unix()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Trim(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetBytes(staleFutureID); !errors.Is(err, ErrMissing) {
		t.Errorf("expected future-skewed trim.txt at -mtimeInterval boundary to re-trim, got %v", err)
	}

	// readTimestampFile boundary: nanos == 0 and nanos == 1.
	tsZero := filepath.Join(dir, "ts0.txt")
	_ = os.WriteFile(tsZero, []byte("0\n"), 0o644)
	if _, ok := readTimestampFile(tsZero); ok {
		t.Error("readTimestampFile(0) must return ok=false")
	}
	tsOne := filepath.Join(dir, "ts1.txt")
	_ = os.WriteFile(tsOne, []byte("1\n"), 0o644)
	if ts, ok := readTimestampFile(tsOne); !ok || ts.UnixNano() != 1 {
		t.Errorf("readTimestampFile(1) = (%v, %v), want (1ns, true)", ts, ok)
	}
}

func TestResolveEnvAndGOFLAGS(t *testing.T) {
	goCacheDir := t.TempDir()
	expireNanos := time.Date(2026, 12, 28, 8, 30, 0, 0, time.UTC).UnixNano()
	if err := os.WriteFile(filepath.Join(goCacheDir, "testexpire.txt"), fmt.Appendf(nil, "%d\n", expireNanos), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("OFFBY_CACHE=off disables cache", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "off")
		t.Setenv("GOCACHE", goCacheDir)
		t.Setenv("GODEBUG", "gocachetest=1,gocacheverify=1")
		opts, err := ResolveEnv("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.Dir != "off" || !opts.DebugTest || !opts.Verify {
			t.Fatalf("unexpected opts: %+v", opts)
		}
		if opts.ExpireTime.UnixNano() != expireNanos {
			t.Errorf("ExpireTime = %d, want %d", opts.ExpireTime.UnixNano(), expireNanos)
		}
	})

	t.Run("relative OFFBY_CACHE returns error and off", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "relative/cache")
		opts, err := ResolveEnv("")
		if err == nil || opts.Dir != "off" {
			t.Fatalf("expected error and Dir=off, got opts=%+v err=%v", opts, err)
		}
	})

	t.Run("GOCACHE=off disables cache", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "")
		t.Setenv("GOCACHE", "off")
		opts, err := ResolveEnv("")
		if err != nil || opts.Dir != "off" {
			t.Fatalf("expected Dir=off, got opts=%+v err=%v", opts, err)
		}
	})

	t.Run("custom GOCACHE redirects offby cache under GOCACHE/offby", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "")
		t.Setenv("GOCACHE", goCacheDir)
		opts, err := ResolveEnv("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := filepath.Join(filepath.Clean(goCacheDir), "offby")
		if opts.Dir != want {
			t.Errorf("Dir = %q, want %q", opts.Dir, want)
		}
	})

	t.Run("relative GOCACHE returns error and off", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "")
		t.Setenv("GOCACHE", "rel/gocache")
		opts, err := ResolveEnv("")
		if err == nil || opts.Dir != "off" {
			t.Fatalf("expected error and Dir=off for relative GOCACHE, got opts=%+v err=%v", opts, err)
		}
	})

	t.Run("default UserCacheDir/offby when OFFBY_CACHE and GOCACHE unset", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "")
		t.Setenv("GOCACHE", "")
		opts, err := ResolveEnv("")
		if err != nil || !filepath.IsAbs(opts.Dir) || filepath.Base(opts.Dir) != "offby" {
			t.Fatalf("expected absolute .../offby dir, got opts=%+v err=%v", opts, err)
		}
	})

	t.Run("goEnvGOCACHE fallback populates ExpireTime when env GOCACHE unset", func(t *testing.T) {
		t.Setenv("OFFBY_CACHE", "")
		t.Setenv("GOCACHE", "")
		opts, err := ResolveEnv(goCacheDir)
		if err != nil || opts.ExpireTime.UnixNano() != expireNanos {
			t.Fatalf("expected ExpireTime from goEnvGOCACHE, got opts=%+v err=%v", opts, err)
		}
	})

	goflagsCases := []struct {
		in           string
		wantCount    int
		wantExplicit bool
	}{
		{"", 1, false},
		{"-race -v=true", 1, false},
		{"-count=1", 1, true},
		{"-count=2", 2, true},
		{"--count=3", 3, true},
		{"-race -test.count=5 -short=true", 5, true},
		{"-count=0", 1, true},
		{"-count=bad", 1, true},
	}
	for _, tc := range goflagsCases {
		gotCount, gotExplicit := GOFLAGSDisablesCache(tc.in)
		if gotCount != tc.wantCount || gotExplicit != tc.wantExplicit {
			t.Errorf("GOFLAGSDisablesCache(%q) = (%d, %v), want (%d, %v)",
				tc.in, gotCount, gotExplicit, tc.wantCount, tc.wantExplicit)
		}
	}
}

func TestCanonicalizeAndComputeTestInputsID(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg", "sub")
	testdataDir := filepath.Join(pkgDir, "testdata")
	tempDir := t.TempDir()
	outsideDir := t.TempDir()

	if err := os.MkdirAll(testdataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(testdataDir, "input.txt")
	if err := os.WriteFile(fixture, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "ext.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseNow := time.Now()
	oldMtime := baseNow.Add(-10 * time.Second)
	if err := os.Chtimes(fixture, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	rawLog := strings.Join([]string{
		"# test log",
		"getenv OFFBY_ID",
		"getenv OFFBY_FLIP_FILE",
		"getenv MY_APP_MODE",
		"stat testdata",
		"open testdata/input.txt",
		"chdir " + tempDir,
		"open flip.1",
		"chdir " + pkgDir,
		"open " + outsideFile,
		"chdir " + testdataDir,
		"open input.txt",
		"",
	}, "\n")

	lines, ok := CanonicalizeProcessTestLog([]byte(rawLog), pkgDir, tempDir, true)
	if !ok {
		t.Fatal("CanonicalizeProcessTestLog returned ok=false")
	}
	merged := FormatTestLog(lines)
	if strings.Contains(string(merged), "OFFBY_ID") || strings.Contains(string(merged), "flip.1") || strings.Contains(string(merged), tempDir) {
		t.Fatalf("internal offby artifacts must be stripped from testlog:\n%s", string(merged))
	}

	// Partial/unflushed check log (requireComplete=false) drops trailing incomplete line
	// and rejects logs that lack even a complete `# test log\n` header line.
	if _, ok := CanonicalizeProcessTestLog([]byte("# test log\npartial"), pkgDir, "", false); !ok {
		t.Error("expected partial check log with complete header to succeed")
	}
	partialLines, ok := CanonicalizeProcessTestLog([]byte("# test log\ngetenv A\ntruncated"), pkgDir, "", false)
	if !ok || len(partialLines) != 1 || partialLines[0] != "getenv A" {
		t.Errorf("unexpected partial check log parse: (%v, %v)", partialLines, ok)
	}

	// Stat entries inside module root invalidate when file metadata changes; stat outside root is ignored.
	statFile := filepath.Join(pkgDir, "stat_target.txt")
	if err := os.WriteFile(statFile, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	statLog := FormatTestLog([]string{"stat " + statFile, "stat " + outsideFile})
	idStat1, err := computeTestInputsIDAt(pkgDir, root, statLog, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte("outside-stat-change"), 0o644); err != nil {
		t.Fatal(err)
	}
	idStatOutside, err := computeTestInputsIDAt(pkgDir, root, statLog, baseNow)
	if err != nil || idStatOutside != idStat1 {
		t.Errorf("stat outside pkgRoot must be ignored: %x vs %x (err=%v)", idStatOutside, idStat1, err)
	}
	if err := os.WriteFile(statFile, []byte("longer-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	idStat2, err := computeTestInputsIDAt(pkgDir, root, statLog, baseNow)
	if err != nil || idStat2 == idStat1 {
		t.Errorf("stat inside pkgRoot must change testInputsID when file changes: %x vs %x (err=%v)", idStat2, idStat1, err)
	}

	t.Setenv("MY_APP_MODE", "alpha")
	id1, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow)
	if err != nil {
		t.Fatalf("computeTestInputsIDAt: %v", err)
	}

	// Identical inputs produce identical ActionID.
	id1Repeat, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow)
	if err != nil || id1 != id1Repeat {
		t.Fatalf("expected deterministic testInputsID, got %x vs %x (err=%v)", id1, id1Repeat, err)
	}

	// Modifying outsideFile (outside module root) must NOT invalidate testInputsID.
	if err := os.WriteFile(outsideFile, []byte("outside-changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	idOutsideChanged, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow)
	if err != nil || idOutsideChanged != id1 {
		t.Errorf("file outside module root should be ignored, got %x vs %x (err=%v)", idOutsideChanged, id1, err)
	}

	// Changing consulted env var MUST change testInputsID.
	t.Setenv("MY_APP_MODE", "beta")
	idEnvChanged, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	if idEnvChanged == id1 {
		t.Error("changing consulted environment variable did not change testInputsID")
	}
	t.Setenv("MY_APP_MODE", "alpha")

	// Modifying fixture inside module root with recent mtime (< ModTimeCutoff) must return ErrFileTooNew.
	recentMtime := baseNow.Add(-500 * time.Millisecond)
	if err := os.Chtimes(fixture, recentMtime, recentMtime); err != nil {
		t.Fatal(err)
	}
	if _, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow); !errors.Is(err, ErrFileTooNew) {
		t.Errorf("expected ErrFileTooNew for recent input file, got %v", err)
	}

	// Exact boundary: mtime age == ModTimeCutoff is accepted (not < ModTimeCutoff).
	exactCutoffMtime := baseNow.Add(-ModTimeCutoff)
	if err := os.Chtimes(fixture, exactCutoffMtime, exactCutoffMtime); err != nil {
		t.Fatal(err)
	}
	idMtimeChanged, err := computeTestInputsIDAt(pkgDir, root, merged, baseNow)
	if err != nil {
		t.Fatalf("exact ModTimeCutoff boundary should succeed, got %v", err)
	}
	if idMtimeChanged == id1 {
		t.Error("updated fixture mtime inside module root must change testInputsID")
	}

	// Adding a new file inside a ReadDir-opened directory must change testInputsID.
	dirLog := FormatTestLog([]string{"open " + testdataDir})
	idDirBefore, err := computeTestInputsIDAt(pkgDir, root, dirLog, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testdataDir, "extra.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	idDirAfter, err := computeTestInputsIDAt(pkgDir, root, dirLog, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	if idDirAfter == idDirBefore {
		t.Error("adding file inside opened directory must change testInputsID")
	}
}

func TestInDirWithSymlinks(t *testing.T) {
	rawBase := t.TempDir()
	realBase := rawBase
	if resolved, err := filepath.EvalSymlinks(rawBase); err == nil {
		realBase = resolved
	}
	realRoot := filepath.Join(realBase, "realroot")
	sub := filepath.Join(realRoot, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(realBase, "linkroot")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Symlinked path against already-canonical realRoot exercises xpath -> dir resolution.
	target := filepath.Join(linkRoot, "pkg", "nonexistent.golden")
	if got := InDir(target, realRoot); got == "" {
		t.Errorf("InDir(%q, %q) = %q, want non-empty", target, realRoot, got)
	}
	// Canonical path against symlinked dir exercises path -> xdir resolution.
	if got := InDir(filepath.Join(realRoot, "pkg"), linkRoot); got == "" {
		t.Errorf("InDir(canonical, linkRoot) = %q, want non-empty", got)
	}
	// Two distinct symlinks into the same realRoot exercises xpath -> xdir resolution.
	linkSub := filepath.Join(realBase, "linksub")
	if err := os.Symlink(sub, linkSub); err == nil {
		if got := InDir(linkSub, linkRoot); got == "" {
			t.Errorf("InDir(linkSub, linkRoot) = %q, want non-empty", got)
		}
	}
	if got := InDir(realBase, realRoot); got != "" {
		t.Errorf("parent dir must not be InDir child: got %q", got)
	}
	// Equal-length with trailing separator (len(".../dirBB") == len(".../dirB/")) must return "".
	dirBB := filepath.Join(realBase, "dirBB")
	dirB := filepath.Join(realBase, "dirB")
	if got := InDir(dirBB, dirB); got != "" {
		t.Errorf("prefix-colliding sibling dirBB vs dirB must not match InDir: got %q", got)
	}
	if got := InDir(realRoot, realRoot); got != "." {
		t.Errorf("exact same dir must return '.', got %q", got)
	}
	if got := InDir("", realRoot); got != "" {
		t.Errorf("empty path must return '', got %q", got)
	}
	if got := InDir(realRoot, ""); got != "" {
		t.Errorf("empty dir must return '', got %q", got)
	}
}
