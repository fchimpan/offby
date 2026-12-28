package cache

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreSaveLookupMergeAndExpiration(t *testing.T) {
	cacheDir := t.TempDir()
	root := t.TempDir()
	pkgDir := filepath.Join(root, "calc")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dc, err := Open(cacheDir, time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	dc.now = func() time.Time { return baseTime }

	spec := PackageSpec{
		ExeID:      NewHash("exe").Sum(),
		FlagsID:    NewHash("flags").Sum(),
		GoEnvTuple: "go1.24 darwin arm64",
		ImportPath: "example.com/calc",
		Dir:        pkgDir,
		Root:       root,
		GoVersion:  "1.24",
		LocalFiles: []LocalFileHash{{Name: "calc.go", SHA256: sha256.Sum256([]byte("package calc\n"))}},
	}
	localID := LocalDigest(spec)
	if dc.HasKnownLocal(localID) {
		t.Fatal("HasKnownLocal must be false before Save")
	}

	id1 := PreBuildActionID(localID, "main-bid", map[string]string{"dep/a": "bid-a", "dep/b": "bid-b"})
	k1 := CheckKey{RelFile: "calc.go", NodeID: 1, Original: ">=", Replacement: ">", RuleName: "comparison-boundary"}
	k2 := CheckKey{RelFile: "calc.go", NodeID: 2, Original: "==", Replacement: "!=", RuleName: "comparison-equality"}
	id2 := PostBuildActionID(spec.ExeID, spec.FlagsID, spec.ImportPath, pkgDir, root, sha256.Sum256([]byte("bin")), []CheckKey{k1, k2})

	log1 := FormatTestLog([]string{"getenv STORE_TEST_ENV"})
	t.Setenv("STORE_TEST_ENV", "v1")

	// Rejects empty IDs and unverified entries (neither Passed nor TimedOut).
	if err := dc.SaveVerify(pkgDir, root, localID, ActionID{}, ActionID{}, log1, []VerifyEntry{{Key: k1, Passed: true}}); err == nil {
		t.Fatal("expected error saving VerifyEntry when both id1 and id2 are zero")
	}
	if err := dc.SaveCover(pkgDir, root, localID, ActionID{}, ActionID{}, log1, []CoverEntry{{Key: k1, Status: "covered"}}); err == nil {
		t.Fatal("expected error saving CoverEntry when both id1 and id2 are zero")
	}
	if err := dc.SaveVerify(pkgDir, root, localID, id1, id2, log1, []VerifyEntry{{Key: k1}}); err == nil {
		t.Fatal("expected error saving unverified entry")
	}

	// Save subset {k1}, then verify {k1} hits while {k1, k2} misses.
	e1 := VerifyEntry{Key: k1, Passed: true, Output: "FAIL Test1", HasBoundary: true, BoundaryStatus: "covered"}
	if err := dc.SaveVerify(pkgDir, root, localID, id1, ActionID{}, log1, []VerifyEntry{e1}); err != nil {
		t.Fatalf("SaveVerify k1: %v", err)
	}
	if !dc.HasKnownLocal(localID) {
		t.Error("expected HasKnownLocal=true after SaveVerify")
	}
	if got, ok := dc.LookupVerify(pkgDir, root, id1, []CheckKey{k1}); !ok || len(got) != 1 || got[0].Output != "FAIL Test1" {
		t.Fatalf("LookupVerify k1 failed: (%+v, %v)", got, ok)
	}
	if _, ok := dc.LookupVerify(pkgDir, root, id1, []CheckKey{k1, k2}); ok {
		t.Fatal("LookupVerify {k1, k2} must miss when only k1 was cached")
	}

	// Save {k2} (TimedOut=true) on the same id1 -> merges with existing {k1} so {k1, k2} now hits on both id1 and id2!
	e2 := VerifyEntry{Key: k2, TimedOut: true, Output: "loop"}
	if err := dc.SaveVerify(pkgDir, root, localID, id1, id2, log1, []VerifyEntry{e2}); err != nil {
		t.Fatalf("SaveVerify merge k2: %v", err)
	}
	for _, lookupID := range []ActionID{id1, id2} {
		got, ok := dc.LookupVerify(pkgDir, root, lookupID, []CheckKey{k1, k2})
		if !ok || len(got) != 2 || !got[0].Passed || !got[1].TimedOut {
			t.Fatalf("LookupVerify merged failed for %x: (%+v, %v)", lookupID, got, ok)
		}
	}

	// Cover save, subset merge, and lookup.
	covID := Subkey(id1, "cover")
	c1 := CoverEntry{Key: k1, Status: "boundary_miss", Hint: "miss", Tests: []CoverSite{{Test: "TestA", File: "calc_test.go", Line: 9}}}
	c2 := CoverEntry{Key: k2, Status: "covered"}
	if err := dc.SaveCover(pkgDir, root, localID, covID, ActionID{}, log1, []CoverEntry{c1}); err != nil {
		t.Fatalf("SaveCover c1: %v", err)
	}
	if _, ok := dc.LookupCover(pkgDir, root, covID, []CheckKey{k1, k2}); ok {
		t.Fatal("LookupCover {k1, k2} must miss when only k1 was cached")
	}
	if err := dc.SaveCover(pkgDir, root, localID, covID, ActionID{}, log1, []CoverEntry{c2}); err != nil {
		t.Fatalf("SaveCover merge c2: %v", err)
	}
	if gotCov, ok := dc.LookupCover(pkgDir, root, covID, []CheckKey{k1, k2}); !ok || len(gotCov) != 2 || gotCov[0].Status != "boundary_miss" || gotCov[1].Status != "covered" {
		t.Fatalf("LookupCover merged failed: (%+v, %v)", gotCov, ok)
	}

	// Expiration via testexpire.txt invalidates HasKnownLocal, LookupVerify, and LookupCover.
	expiredDC, err := Open(cacheDir, baseTime.Add(time.Second), false)
	if err != nil {
		t.Fatal(err)
	}
	if expiredDC.HasKnownLocal(localID) {
		t.Error("expired cache must report HasKnownLocal=false")
	}
	if _, ok := expiredDC.LookupVerify(pkgDir, root, id1, []CheckKey{k1}); ok {
		t.Error("expired cache must miss LookupVerify")
	}
	if _, ok := expiredDC.LookupCover(pkgDir, root, covID, []CheckKey{k1}); ok {
		t.Error("expired cache must miss LookupCover")
	}

	// HashFileSHA256 hashes existing file and returns error on missing file.
	samplePath := filepath.Join(pkgDir, "sample.bin")
	if err := os.WriteFile(samplePath, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := HashFileSHA256(samplePath)
	if err != nil || sum != sha256.Sum256([]byte("abc")) {
		t.Errorf("HashFileSHA256 mismatch: (%x, %v)", sum, err)
	}
	if _, err := HashFileSHA256(filepath.Join(pkgDir, "missing.bin")); err == nil {
		t.Error("expected error for missing file")
	}
}
