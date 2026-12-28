package cache

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
)

const payloadSchemaVersion = 1

// CheckKey uniquely identifies a check point within its package directory.
type CheckKey struct {
	RelFile     string `json:"rel_file"`
	NodeID      int    `json:"node_id"`
	Original    string `json:"original"`
	Replacement string `json:"replacement"`
	RuleName    string `json:"rule"`
}

// CompareCheckKey orders two CheckKeys deterministically.
func CompareCheckKey(a, b CheckKey) int {
	return cmp.Or(
		cmp.Compare(a.RelFile, b.RelFile),
		cmp.Compare(a.NodeID, b.NodeID),
		cmp.Compare(a.Original, b.Original),
		cmp.Compare(a.Replacement, b.Replacement),
		cmp.Compare(a.RuleName, b.RuleName),
	)
}

// VerifyEntry stores the cached verification outcome of one check point.
type VerifyEntry struct {
	Key            CheckKey `json:"key"`
	Passed         bool     `json:"passed"`
	TimedOut       bool     `json:"timed_out,omitempty"`
	Output         string   `json:"output,omitempty"`
	HasBoundary    bool     `json:"has_boundary,omitempty"`
	BoundaryStatus string   `json:"boundary_status,omitempty"`
}

// CoverPair holds formatted LHS and RHS operand samples in cached coverage entries.
type CoverPair struct {
	LHS string `json:"lhs"`
	RHS string `json:"rhs"`
}

// CoverSite identifies a reaching test call site relative to the package directory.
type CoverSite struct {
	Test string `json:"test,omitempty"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
}

// CoverEntry stores the cached baseline boundary coverage of one ordered check point.
type CoverEntry struct {
	Key     CheckKey    `json:"key"`
	Status  string      `json:"status"`
	Hint    string      `json:"hint,omitempty"`
	Less    *CoverPair  `json:"less,omitempty"`
	Greater *CoverPair  `json:"greater,omitempty"`
	Tests   []CoverSite `json:"tests,omitempty"`
}

type verifyPayload struct {
	Version int           `json:"version"`
	Entries []VerifyEntry `json:"entries"`
}

type coverPayload struct {
	Version int          `json:"version"`
	Entries []CoverEntry `json:"entries"`
}

// LocalFileHash pairs a package-relative filename with its SHA-256 content digest.
type LocalFileHash struct {
	Name   string
	SHA256 [sha256.Size]byte
}

// PackageSpec describes the inputs identifying a package build and its runtime root.
type PackageSpec struct {
	ExeID           ActionID
	FlagsID         ActionID
	GoEnvTuple      string
	ImportPath      string
	Dir             string
	Root            string
	GoVersion       string
	LocalFiles      []LocalFileHash
	TestMainBuildID string
	TestDepBuildIDs map[string]string
}

// LocalDigest computes a fast 0-subprocess ActionID over the tool binary, flags,
// package metadata, and raw SHA-256 hashes of all package-local source/test/embed files.
func LocalDigest(spec PackageSpec) ActionID {
	h := NewHash("pkgLocalDigest-v1")
	fmt.Fprintf(h, "exe %x\nflags %x\ngoenv %s\n", spec.ExeID, spec.FlagsID, spec.GoEnvTuple)
	fmt.Fprintf(h, "pkg %q dir %q root %q gover %q\n", spec.ImportPath, spec.Dir, spec.Root, spec.GoVersion)
	for _, f := range spec.LocalFiles {
		fmt.Fprintf(h, "file %q %x\n", f.Name, f.SHA256)
	}
	return h.Sum()
}

// PreBuildActionID computes the full pre-link ActionID (`id1`) incorporating LocalDigest
// together with `<pkg>.test` and all transitive test dependency BuildIDs.
func PreBuildActionID(localID ActionID, testMainBuildID string, testDepBuildIDs map[string]string) ActionID {
	h := NewHash("testResultPreBuild-v1")
	fmt.Fprintf(h, "local %x\ntestmain %s\n", localID, testMainBuildID)
	deps := make([]string, 0, len(testDepBuildIDs))
	for dep := range testDepBuildIDs {
		deps = append(deps, dep)
	}
	sort.Strings(deps)
	for _, dep := range deps {
		fmt.Fprintf(h, "dep %q %s\n", dep, testDepBuildIDs[dep])
	}
	return h.Sum()
}

// PostBuildActionID computes the post-link ActionID (`id2`) from the compiled test binary
// content hash and the ordered list of instrumented CheckKeys.
func PostBuildActionID(exeID, flagsID ActionID, importPath, dir, root string, binSHA256 [sha256.Size]byte, keys []CheckKey) ActionID {
	h := NewHash("testResultPostBuild-v1")
	fmt.Fprintf(h, "exe %x\nflags %x\n", exeID, flagsID)
	fmt.Fprintf(h, "pkg %q dir %q root %q\n", importPath, dir, root)
	fmt.Fprintf(h, "binary %x\n", binSHA256)
	for _, k := range keys {
		fmt.Fprintf(h, "check %q %d %s %s %s\n", k.RelFile, k.NodeID, k.Original, k.Replacement, k.RuleName)
	}
	return h.Sum()
}

func knownLocalKey(localID ActionID) ActionID {
	return Subkey(localID, "known-local")
}

// HasKnownLocal reports whether localID has ever been stored in c (and is not expired
// by `go clean -testcache`), allowing callers to skip `go list -test -export` on cold
// or edited packages in 0 subprocesses.
func (c *DiskCache) HasKnownLocal(localID ActionID) bool {
	if c == nil || c.verify {
		return false
	}
	entry, err := c.getEntry(knownLocalKey(localID))
	if err != nil {
		return false
	}
	if !c.expire.IsZero() && entry.Time.Before(c.expire) {
		return false
	}
	return true
}

// MarkKnownLocal records a lightweight marker indicating localID has a saved cache entry.
func (c *DiskCache) MarkKnownLocal(localID ActionID) {
	if c == nil || localID == (ActionID{}) {
		return
	}
	_, _ = c.PutBytes(knownLocalKey(localID), []byte("1\n"))
}

// LookupPayload performs the two-level `go test` cache lookup:
//  1. Load `# test log\n` stored at testID.
//  2. Compute testInputsID over current env vars and module-local opened/statted files.
//  3. Load and expiration-check the payload at Subkey(testID, testInputsID).
func (c *DiskCache) LookupPayload(pkgDir, pkgRoot string, testID ActionID) ([]byte, error) {
	if c == nil || testID == (ActionID{}) {
		return nil, ErrMissing
	}
	testlog, _, err := c.GetBytes(testID)
	if err != nil {
		return nil, err
	}
	inputsID, err := ComputeTestInputsID(pkgDir, pkgRoot, testlog)
	if err != nil {
		return nil, err
	}
	data, entry, err := c.GetBytes(TestAndInputKey(testID, inputsID))
	if err != nil {
		return nil, err
	}
	if !c.expire.IsZero() && entry.Time.Before(c.expire) {
		return nil, fmt.Errorf("%w: expired due to go clean -testcache", ErrMissing)
	}
	return data, nil
}

// LookupVerify fetches cached VerifyEntries matching every requested key in keys.
func (c *DiskCache) LookupVerify(pkgDir, pkgRoot string, testID ActionID, keys []CheckKey) ([]VerifyEntry, bool) {
	data, err := c.LookupPayload(pkgDir, pkgRoot, testID)
	if err != nil {
		return nil, false
	}
	var payload verifyPayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.Version != payloadSchemaVersion {
		return nil, false
	}
	byKey := make(map[CheckKey]VerifyEntry, len(payload.Entries))
	for _, e := range payload.Entries {
		byKey[e.Key] = e
	}
	out := make([]VerifyEntry, len(keys))
	for i, k := range keys {
		e, ok := byKey[k]
		if !ok || (!e.Passed && !e.TimedOut) {
			return nil, false
		}
		out[i] = e
	}
	return out, true
}

// LookupCover fetches cached CoverEntries matching every requested key in keys.
func (c *DiskCache) LookupCover(pkgDir, pkgRoot string, testID ActionID, keys []CheckKey) ([]CoverEntry, bool) {
	data, err := c.LookupPayload(pkgDir, pkgRoot, testID)
	if err != nil {
		return nil, false
	}
	var payload coverPayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.Version != payloadSchemaVersion {
		return nil, false
	}
	byKey := make(map[CheckKey]CoverEntry, len(payload.Entries))
	for _, e := range payload.Entries {
		byKey[e.Key] = e
	}
	out := make([]CoverEntry, len(keys))
	for i, k := range keys {
		e, ok := byKey[k]
		if !ok {
			return nil, false
		}
		out[i] = e
	}
	return out, true
}

// SaveVerify merges newEntries with any existing valid entries at id1, validates testlog
// inputs, and stores the two-level entry under id1, id2, and localID.
func (c *DiskCache) SaveVerify(pkgDir, pkgRoot string, localID, id1, id2 ActionID, testlog []byte, newEntries []VerifyEntry) error {
	if c == nil || len(newEntries) == 0 || (id1 == (ActionID{}) && id2 == (ActionID{})) {
		return ErrMissing
	}
	for _, e := range newEntries {
		if !e.Passed && !e.TimedOut {
			return ErrBadTestInputs
		}
	}
	if _, err := ComputeTestInputsID(pkgDir, pkgRoot, testlog); err != nil {
		return err
	}

	merged := make(map[CheckKey]VerifyEntry, len(newEntries))
	testlog = c.mergeExistingVerify(pkgDir, pkgRoot, id1, testlog, merged)
	for _, e := range newEntries {
		merged[e.Key] = e
	}

	list := make([]VerifyEntry, 0, len(merged))
	for _, e := range merged {
		list = append(list, e)
	}
	slices.SortFunc(list, func(a, b VerifyEntry) int {
		return CompareCheckKey(a.Key, b.Key)
	})
	raw, err := json.Marshal(verifyPayload{Version: payloadSchemaVersion, Entries: list})
	if err != nil { //offby:skip
		return err
	}
	if err := c.storeTwoLevel(pkgDir, pkgRoot, id1, id2, testlog, raw); err != nil {
		return err
	}
	c.MarkKnownLocal(localID)
	return nil
}

func (c *DiskCache) mergeExistingVerify(pkgDir, pkgRoot string, id1 ActionID, testlog []byte, dst map[CheckKey]VerifyEntry) []byte {
	if id1 == (ActionID{}) {
		return testlog
	}
	prevLog, _, err := c.GetBytes(id1)
	if err != nil {
		return testlog
	}
	prevData, err := c.LookupPayload(pkgDir, pkgRoot, id1)
	if err != nil {
		return testlog
	}
	var prev verifyPayload
	if json.Unmarshal(prevData, &prev) != nil || prev.Version != payloadSchemaVersion {
		return testlog
	}
	combinedLog, ok := MergeTestLogs(prevLog, testlog, pkgDir)
	if !ok { //offby:skip -- both logs were already validated by LookupPayload and SaveVerify
		return testlog
	}
	if _, err := ComputeTestInputsID(pkgDir, pkgRoot, combinedLog); err != nil { //offby:skip
		return testlog
	}
	for _, e := range prev.Entries {
		dst[e.Key] = e
	}
	return combinedLog
}

// SaveCover merges newEntries with any existing valid coverage entries at id1 and stores
// the two-level entry under id1, id2, and localID.
func (c *DiskCache) SaveCover(pkgDir, pkgRoot string, localID, id1, id2 ActionID, testlog []byte, newEntries []CoverEntry) error {
	if c == nil || len(newEntries) == 0 || (id1 == (ActionID{}) && id2 == (ActionID{})) {
		return ErrMissing
	}
	if _, err := ComputeTestInputsID(pkgDir, pkgRoot, testlog); err != nil {
		return err
	}

	merged := make(map[CheckKey]CoverEntry, len(newEntries))
	testlog = c.mergeExistingCover(pkgDir, pkgRoot, id1, testlog, merged)
	for _, e := range newEntries {
		merged[e.Key] = e
	}

	list := make([]CoverEntry, 0, len(merged))
	for _, e := range merged {
		list = append(list, e)
	}
	slices.SortFunc(list, func(a, b CoverEntry) int {
		return CompareCheckKey(a.Key, b.Key)
	})
	raw, err := json.Marshal(coverPayload{Version: payloadSchemaVersion, Entries: list})
	if err != nil { //offby:skip
		return err
	}
	if err := c.storeTwoLevel(pkgDir, pkgRoot, id1, id2, testlog, raw); err != nil {
		return err
	}
	c.MarkKnownLocal(localID)
	return nil
}

func (c *DiskCache) mergeExistingCover(pkgDir, pkgRoot string, id1 ActionID, testlog []byte, dst map[CheckKey]CoverEntry) []byte {
	if id1 == (ActionID{}) {
		return testlog
	}
	prevLog, _, err := c.GetBytes(id1)
	if err != nil {
		return testlog
	}
	prevData, err := c.LookupPayload(pkgDir, pkgRoot, id1)
	if err != nil {
		return testlog
	}
	var prev coverPayload
	if json.Unmarshal(prevData, &prev) != nil || prev.Version != payloadSchemaVersion {
		return testlog
	}
	combinedLog, ok := MergeTestLogs(prevLog, testlog, pkgDir)
	if !ok { //offby:skip -- both logs were already validated
		return testlog
	}
	if _, err := ComputeTestInputsID(pkgDir, pkgRoot, combinedLog); err != nil { //offby:skip
		return testlog
	}
	for _, e := range prev.Entries {
		dst[e.Key] = e
	}
	return combinedLog
}

func (c *DiskCache) storeTwoLevel(pkgDir, pkgRoot string, id1, id2 ActionID, testlog, payload []byte) error {
	inputsID, err := ComputeTestInputsID(pkgDir, pkgRoot, testlog)
	if err != nil { //offby:skip -- caller already validated ComputeTestInputsID
		return err
	}
	for _, id := range []ActionID{id1, id2} {
		if id == (ActionID{}) {
			continue
		}
		if _, err := c.PutBytes(id, testlog); err != nil {
			return err
		}
		if _, err := c.PutBytes(TestAndInputKey(id, inputsID), payload); err != nil {
			return err
		}
	}
	return nil
}

// HashFileSHA256 computes the SHA-256 digest of path by streaming its contents.
func HashFileSHA256(path string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	_ = f.Close()
	if copyErr != nil { //offby:skip
		return zero, copyErr
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum, nil
}
