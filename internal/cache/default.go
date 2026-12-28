package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// EnvOptions describes cache-related environment settings resolved from the
// process environment and `go env`.
type EnvOptions struct {
	Dir        string    // absolute offby cache directory, or "off" when disabled
	ExpireTime time.Time // timestamp from $GOCACHE/testexpire.txt (`go clean -testcache`)
	DebugTest  bool      // GODEBUG contains gocachetest=1
	Verify     bool      // GODEBUG contains gocacheverify=1
}

// ResolveEnv determines the active offby cache directory, `go clean -testcache`
// expiration timestamp, and GODEBUG flags following cmd/go/internal/cache rules.
//
// Precedence for cache directory:
//  1. OFFBY_CACHE="off" disables caching; OFFBY_CACHE="/abs/path" selects that directory
//     (relative paths disable caching, matching GOCACHE rules in cmd/go).
//  2. GOCACHE="off" (from env or goEnvGOCACHE) disables caching.
//  3. When GOCACHE is explicitly redirected away from os.UserCacheDir()/go-build
//     (e.g. isolated CI/container/sandbox GOCACHE=/tmp/gocache), offby uses $GOCACHE/offby.
//  4. Otherwise os.UserCacheDir()/offby is used, falling back to $GOCACHE/offby.
func ResolveEnv(goEnvGOCACHE string) (EnvOptions, error) {
	debugTest, verify := parseGODEBUG(os.Getenv("GODEBUG"))
	opts := EnvOptions{
		DebugTest: debugTest,
		Verify:    verify,
	}

	userCacheDir, userCacheErr := os.UserCacheDir()
	defaultGoCache := ""
	if userCacheErr == nil && userCacheDir != "" {
		defaultGoCache = filepath.Join(userCacheDir, "go-build")
	}

	goCache := os.Getenv("GOCACHE")
	if goCache == "" {
		goCache = strings.TrimSpace(goEnvGOCACHE)
	}
	if goCache == "" && defaultGoCache != "" { //offby:skip -- fallback when neither env nor go env provides GOCACHE
		goCache = defaultGoCache
	}
	if goCache != "" && goCache != "off" && filepath.IsAbs(goCache) {
		if t, ok := readTimestampFile(filepath.Join(goCache, "testexpire.txt")); ok {
			opts.ExpireTime = t
		}
	}

	if offbyCache := os.Getenv("OFFBY_CACHE"); offbyCache != "" {
		if offbyCache == "off" {
			opts.Dir = "off"
			return opts, nil
		}
		if !filepath.IsAbs(offbyCache) {
			opts.Dir = "off"
			return opts, fmt.Errorf("OFFBY_CACHE is not an absolute path: %q", offbyCache)
		}
		opts.Dir = filepath.Clean(offbyCache)
		return opts, nil
	}

	if goCache == "off" {
		opts.Dir = "off"
		return opts, nil
	}
	if goCache != "" && !filepath.IsAbs(goCache) {
		opts.Dir = "off"
		return opts, fmt.Errorf("GOCACHE is not an absolute path: %q", goCache)
	}

	if goCache != "" && defaultGoCache != "" && filepath.Clean(goCache) != filepath.Clean(defaultGoCache) {
		opts.Dir = filepath.Join(filepath.Clean(goCache), "offby")
		return opts, nil
	}
	if userCacheErr == nil && userCacheDir != "" && filepath.IsAbs(userCacheDir) { //offby:skip -- os.UserCacheDir fallback guard
		opts.Dir = filepath.Join(userCacheDir, "offby")
		return opts, nil
	}
	if goCache != "" && filepath.IsAbs(goCache) { //offby:skip -- unreachable when os.UserCacheDir succeeds on host OS
		opts.Dir = filepath.Join(filepath.Clean(goCache), "offby")
		return opts, nil
	}

	opts.Dir = "off"
	return opts, fmt.Errorf("cache directory could not be determined")
}

func parseGODEBUG(raw string) (debugTest, verify bool) {
	if raw == "" {
		return false, false
	}
	for item := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			continue
		}
		switch k {
		case "gocachetest":
			debugTest = v == "1"
		case "gocacheverify":
			verify = v == "1"
		}
	}
	return debugTest, verify
}

// GOFLAGSDisablesCache reports whether a GOFLAGS value specifies -count or -test.count,
// returning the parsed positive count when present.
func GOFLAGSDisablesCache(goflags string) (count int, explicit bool) {
	for tok := range strings.FieldsSeq(goflags) {
		for _, prefix := range []string{"-count=", "--count=", "-test.count=", "--test.count="} {
			if val, ok := strings.CutPrefix(tok, prefix); ok {
				val = strings.Trim(val, `"'`)
				if n, err := strconv.Atoi(val); err == nil {
					return max(1, n), true
				}
				return 1, true
			}
		}
	}
	return 1, false
}
