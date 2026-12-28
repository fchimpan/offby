package cache

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// TestLogMagic is the header written by testing/internal/testdeps.StartTestLog.
var TestLogMagic = []byte("# test log\n")

// ModTimeCutoff is the minimum age required for regular files opened during a test
// to avoid sub-second filesystem mtime precision races, matching cmd/go/internal/test.
const ModTimeCutoff = 2 * time.Second

var (
	// ErrBadTestInputs indicates a missing or malformed `# test log` stream.
	ErrBadTestInputs = errors.New("malformed test inputs log")
	// ErrFileTooNew indicates a regular file opened by the test was modified within ModTimeCutoff.
	ErrFileTooNew = errors.New("file used as test input is too new")
)

var internalOffbyEnvKeys = map[string]bool{
	"OFFBY_ID":             true,
	"OFFBY_PKG":            true,
	"OFFBY_HIT_FILE":       true,
	"OFFBY_HIT_PKG":        true,
	"OFFBY_TESTS_FILE":     true,
	"OFFBY_SITES_FILE":     true,
	"OFFBY_LOOP_BOUND":     true,
	"OFFBY_PKG_LOOP_BOUND": true,
	"OFFBY_LOOP_FILE":      true,
	"OFFBY_FLIP_FILE":      true,
}

// TestAndInputKey derives the second-level lookup key from (testID, testInputsID),
// matching cmd/go/internal/test.testAndInputKey.
func TestAndInputKey(testID, testInputsID ActionID) ActionID {
	return Subkey(testID, fmt.Sprintf("inputs:%x", testInputsID))
}

// CanonicalizeProcessTestLog validates or extracts complete `# test log\n` entries
// from one test binary execution starting with working directory pkgDir, resolving
// relative stat/open paths against that process's active pwd (tracking chdir),
// and filtering out offby's internal runtime env keys and scratch tempDir files.
//
// When requireComplete is true (used for baseline execution), data must start with
// `# test log\n` and end with `\n`.
func CanonicalizeProcessTestLog(data []byte, pkgDir, tempDir string, requireComplete bool) ([]string, bool) {
	if !bytes.HasPrefix(data, TestLogMagic) {
		return nil, false
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		if requireComplete {
			return nil, false
		}
		lastNL := bytes.LastIndexByte(data, '\n')
		if lastNL < len(TestLogMagic)-1 {
			return nil, false
		}
		data = data[:lastNL+1]
	}

	body := bytes.TrimPrefix(data, TestLogMagic)
	pwd := pkgDir
	var out []string
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		op, name, found := strings.Cut(string(line), " ")
		if !found || name == "" {
			if requireComplete {
				return nil, false
			}
			continue
		}
		switch op {
		case "getenv":
			if internalOffbyEnvKeys[name] {
				continue
			}
			out = append(out, "getenv "+name)
		case "chdir":
			if !filepath.IsAbs(name) && pwd != "" { //offby:skip -- filepath.Join("", rel) is equivalent when pwd == ""
				name = filepath.Join(pwd, name)
			}
			pwd = name
			if tempDir != "" && InDir(name, tempDir) != "" {
				continue
			}
			out = append(out, "chdir "+name)
		case "stat", "open":
			if !filepath.IsAbs(name) && pwd != "" { //offby:skip -- filepath.Join("", rel) is equivalent when pwd == ""
				name = filepath.Join(pwd, name)
			}
			if tempDir != "" && InDir(name, tempDir) != "" {
				continue
			}
			out = append(out, op+" "+name)
		default:
			if requireComplete {
				return nil, false
			}
		}
	}
	return out, true
}

// FormatTestLog formats deduplicated canonical testlog lines with the `# test log\n` header.
func FormatTestLog(lines []string) []byte {
	var b bytes.Buffer
	b.Write(TestLogMagic)
	seen := make(map[string]bool, len(lines))
	for _, line := range lines {
		if line == "" || strings.Contains(line, "\n") || seen[line] {
			continue
		}
		seen[line] = true
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// MergeTestLogs merges two valid `# test log\n` payloads, deduplicating lines in order.
func MergeTestLogs(a, b []byte, pkgDir string) ([]byte, bool) {
	linesA, okA := CanonicalizeProcessTestLog(a, pkgDir, "", true)
	linesB, okB := CanonicalizeProcessTestLog(b, pkgDir, "", true)
	if !okA || !okB {
		return nil, false
	}
	combined := make([]string, 0, len(linesA)+len(linesB))
	combined = append(combined, linesA...)
	combined = append(combined, linesB...)
	return FormatTestLog(combined), true
}

// ComputeTestInputsID computes the runtime test inputs hash for testlog, matching
// cmd/go/internal/test.computeTestInputsID:
//   - Always hashes GODEBUG (consulted implicitly by the Go runtime).
//   - Hashes values of every logged `getenv` variable.
//   - Hashes `chdir` target stat metadata and updates pwd.
//   - Hashes `stat` and `open` metadata for paths inside pkgRoot (ignoring files
//     outside the module/GOPATH/GOROOT root), rejecting regular `open` files
//     modified within ModTimeCutoff (2s).
func ComputeTestInputsID(pkgDir, pkgRoot string, testlog []byte) (ActionID, error) {
	return computeTestInputsIDAt(pkgDir, pkgRoot, testlog, time.Now())
}

func computeTestInputsIDAt(pkgDir, pkgRoot string, testlog []byte, now time.Time) (ActionID, error) {
	if !bytes.HasPrefix(testlog, TestLogMagic) || len(testlog) == 0 || testlog[len(testlog)-1] != '\n' {
		return ActionID{}, ErrBadTestInputs
	}
	body := bytes.TrimPrefix(testlog, TestLogMagic)
	h := NewHash("testInputs")
	fmt.Fprintf(h, "env GODEBUG %x\n", hashGetenv("GODEBUG"))

	pwd := pkgDir
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		op, name, found := strings.Cut(string(line), " ")
		if !found {
			return ActionID{}, ErrBadTestInputs
		}
		switch op {
		case "getenv":
			if internalOffbyEnvKeys[name] {
				continue
			}
			fmt.Fprintf(h, "env %s %x\n", name, hashGetenv(name))
		case "chdir":
			if !filepath.IsAbs(name) && pwd != "" { //offby:skip -- filepath.Join("", rel) is equivalent when pwd == ""
				name = filepath.Join(pwd, name)
			}
			pwd = name
			fmt.Fprintf(h, "chdir %s %x\n", name, hashStat(name))
		case "stat":
			if !filepath.IsAbs(name) && pwd != "" { //offby:skip -- filepath.Join("", rel) is equivalent when pwd == ""
				name = filepath.Join(pwd, name)
			}
			if pkgRoot == "" || InDir(name, pkgRoot) == "" {
				break
			}
			fmt.Fprintf(h, "stat %s %x\n", name, hashStat(name))
		case "open":
			if !filepath.IsAbs(name) && pwd != "" { //offby:skip -- filepath.Join("", rel) is equivalent when pwd == ""
				name = filepath.Join(pwd, name)
			}
			if pkgRoot == "" || InDir(name, pkgRoot) == "" {
				break
			}
			fh, err := hashOpenAt(name, now)
			if err != nil {
				return ActionID{}, err
			}
			fmt.Fprintf(h, "open %s %x\n", name, fh)
		default:
			return ActionID{}, ErrBadTestInputs
		}
	}
	return h.Sum(), nil
}

func hashGetenv(name string) ActionID {
	h := NewHash("getenv")
	v, ok := os.LookupEnv(name)
	if !ok {
		h.Write([]byte{0})
	} else {
		h.Write([]byte{1})
		h.Write([]byte(v))
	}
	return h.Sum()
}

func hashOpenAt(name string, now time.Time) (ActionID, error) {
	h := NewHash("open")
	info, err := os.Stat(name)
	if err != nil {
		fmt.Fprintf(h, "err %v\n", err)
		return h.Sum(), nil
	}
	hashWriteStat(h, info)
	if info.IsDir() {
		entries, err := os.ReadDir(name)
		if err != nil { //offby:skip -- OS read error on directory after Stat succeeded
			fmt.Fprintf(h, "err %v\n", err)
		}
		for _, f := range entries {
			fmt.Fprintf(h, "file %s ", f.Name())
			finfo, err := f.Info()
			if err != nil { //offby:skip -- race where dir entry vanished during ReadDir
				fmt.Fprintf(h, "err %v\n", err)
			} else {
				hashWriteStat(h, finfo)
			}
		}
	} else if info.Mode().IsRegular() {
		if now.Sub(info.ModTime()) < ModTimeCutoff {
			return ActionID{}, ErrFileTooNew
		}
	}
	return h.Sum(), nil
}

//offby:skip
func hashStat(name string) ActionID {
	h := NewHash("stat")
	if info, err := os.Stat(name); err != nil {
		fmt.Fprintf(h, "err %v\n", err)
	} else {
		hashWriteStat(h, info)
	}
	if info, err := os.Lstat(name); err != nil {
		fmt.Fprintf(h, "err %v\n", err)
	} else {
		hashWriteStat(h, info)
	}
	return h.Sum()
}

func hashWriteStat(w io.Writer, info fs.FileInfo) {
	fmt.Fprintf(w, "stat %d %x %v %v\n", info.Size(), uint64(info.Mode()), info.ModTime().UTC(), info.IsDir())
}

// InDir reports whether path is lexically or via symlinks inside dir, returning
// the relative path ("." when equal) or "" when outside, matching cmd/go/internal/search.InDir.
func InDir(path, dir string) string {
	if dir == "" || path == "" {
		return ""
	}
	if rel, ok := inDirLex(path, dir); ok {
		return rel
	}
	xpath := evalPathOrParent(path)
	if xpath != "" && xpath != path {
		if rel, ok := inDirLex(xpath, dir); ok {
			return rel
		}
	}
	xdir, err := filepath.EvalSymlinks(dir)
	if err == nil && xdir != dir {
		if rel, ok := inDirLex(path, xdir); ok {
			return rel
		}
		if xpath != "" {
			if rel, ok := inDirLex(xpath, xdir); ok {
				return rel
			}
		}
	}
	return ""
}

func evalPathOrParent(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	parent := filepath.Dir(p)
	if parent == p {
		return ""
	}
	if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(resolvedParent, filepath.Base(p))
	}
	return ""
}

func inDirLex(path, dir string) (string, bool) {
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	if samePathElem(cleanPath, cleanDir) {
		return ".", true
	}
	if !strings.HasSuffix(cleanDir, string(filepath.Separator)) {
		cleanDir += string(filepath.Separator)
	}
	if len(cleanPath) <= len(cleanDir) { //offby:skip -- cleanPath has no trailing slash (except root caught above), so equality also fails samePathElem
		return "", false
	}
	prefix := cleanPath[:len(cleanDir)]
	if !samePathElem(prefix, cleanDir) {
		return "", false
	}
	return cleanPath[len(cleanDir):], true
}

func samePathElem(a, b string) bool {
	if runtime.GOOS == "windows" { //offby:skip -- OS-specific case-folding check
		return strings.EqualFold(a, b)
	}
	return a == b
}
