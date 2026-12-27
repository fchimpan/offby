package linter

import (
	"go/token"
	"reflect"
	"strings"
	"testing"
)

func makeV2Header() []byte {
	return []byte{baselineMagicV2, 'O', 'F', 'B', 0, 0, 0, 0}
}

func putTestSlotStr(slot []byte, pos int, s string) {
	slot[pos] = byte(len(s))
	copy(slot[pos+1:], s)
}

func TestParseBaselineHits(t *testing.T) {
	t.Run("empty_invalid_and_poisoned_headers", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"nil", nil},
			{"empty", []byte{}},
			{"unknown_magic_0", []byte{0, 1, 1}},
			{"unknown_magic_3", []byte{3, 'O', 'F', 'B', 0, 0, 0, 0}},
			{"short_v2_magic_3_bytes", []byte{2, 'O', 'F'}},
			{"bad_v2_tag_M", []byte{2, 'X', 'F', 'B'}},
			{"bad_v2_tag_U", []byte{2, 'O', 'X', 'B'}},
			{"bad_v2_tag_T", []byte{2, 'O', 'F', 'X'}},
			{"poisoned_5_byte_header", []byte{2, 'O', 'F', 'B', 1}},
			{"poisoned_with_slots_present", []byte{2, 'O', 'F', 'B', 1, 0, 0, 0, 1, 1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reached, hits := ParseBaselineHits(tc.data)
				if reached != nil || hits != nil {
					t.Fatalf("expected fail-safe (nil, nil), got (%v, %v)", reached, hits)
				}
			})
		}
	})

	t.Run("v1_legacy_bitmap", func(t *testing.T) {
		reached, hits := ParseBaselineHits([]byte{1, 1, 0, 2})
		if hits != nil {
			t.Fatalf("v1 format must return nil hits map, got %v", hits)
		}
		if reached == nil || !reached[1] || reached[2] || !reached[3] || len(reached) != 2 {
			t.Fatalf("unexpected v1 reached map: %v", reached)
		}
	})

	t.Run("v2_minimal_4_byte_and_8_byte_headers_mean_zero_reached", func(t *testing.T) {
		for _, hdr := range [][]byte{
			{baselineMagicV2, 'O', 'F', 'B'},
			{baselineMagicV2, 'O', 'F', 'B', 0},
			makeV2Header(),
		} {
			reached, hits := ParseBaselineHits(hdr)
			if reached == nil || hits == nil {
				t.Fatalf("valid unpoisoned header (len=%d) must return non-nil empty maps, got (%v, %v)", len(hdr), reached, hits)
			}
			if len(reached) != 0 || len(hits) != 0 {
				t.Fatalf("expected empty maps, got (%v, %v)", reached, hits)
			}
		}
	})

	t.Run("v2_isolated_flag_bytes_and_partial_trailing_slot", func(t *testing.T) {
		// 2 full slots + 2 trailing bytes for slot 3 (Reached=1, BoundaryHit=1).
		buf := make([]byte, BaselineHeaderSize+2*BaselineSlotSize+2)
		copy(buf, makeV2Header())

		// Slot 1: isolated flag bytes + sample strings starting at BaselineSampleOffset (8).
		s1 := buf[BaselineHeaderSize : BaselineHeaderSize+BaselineSlotSize]
		s1[baselineSlotByteReached] = 1
		s1[baselineSlotByteLT] = 1
		s1[baselineSlotByteGT] = 1
		s1[baselineSlotByteVaryLHS] = 1
		s1[baselineSlotByteVaryRHS] = 1
		maxStr := strings.Repeat("x", BaselineMaxSampleLen)
		putTestSlotStr(s1, BaselineSampleOffset, maxStr)
		putTestSlotStr(s1, BaselineSampleOffset+29, "18")
		putTestSlotStr(s1, BaselineSampleOffset+58, "25")
		putTestSlotStr(s1, BaselineSampleOffset+87, "30")

		// Slot 2: zero flags (unreached, must be skipped).

		// Slot 3: trailing 2-byte write (Reached + BoundaryHit only, no sample payload).
		s3Off := BaselineHeaderSize + 2*BaselineSlotSize
		buf[s3Off+baselineSlotByteReached] = 1
		buf[s3Off+baselineSlotByteBoundary] = 1

		reached, hits := ParseBaselineHits(buf)
		if !reached[1] || reached[2] || !reached[3] {
			t.Fatalf("unexpected reached map: %v", reached)
		}
		h1, ok := hits[1]
		if !ok || !h1.Reached || h1.BoundaryHit || !h1.SawLT || !h1.SawGT || !h1.VaryLHS || !h1.VaryRHS {
			t.Fatalf("unexpected slot 1 flags: %+v", h1)
		}
		if h1.LTA != maxStr || h1.LTB != "18" || h1.GTA != "25" || h1.GTB != "30" {
			t.Fatalf("unexpected slot 1 samples: %+v", h1)
		}

		if _, exists := hits[2]; exists {
			t.Fatalf("zero-flag slot 2 should be absent, got %+v", hits[2])
		}

		h3, ok := hits[3]
		if !ok || !h3.Reached || !h3.BoundaryHit || h3.SawLT || h3.LTA != "" || h3.LTB != "" {
			t.Fatalf("unexpected trailing 2-byte slot 3: %+v", h3)
		}
	})
}

func TestSlotFlagAndReadSlotStringBoundaries(t *testing.T) {
	if slotFlag([]byte{1}, 1) {
		t.Error("idx == len(slot) must be false")
	}
	if slotFlag([]byte{1}, 2) {
		t.Error("idx > len(slot) must be false")
	}
	if slotFlag([]byte{0}, 0) {
		t.Error("zero flag byte must be false")
	}
	if !slotFlag([]byte{1}, 0) {
		t.Error("non-zero flag byte must be true")
	}

	// pos >= len(slot)
	if got := readSlotString([]byte{1}, 1); got != "" {
		t.Errorf("pos == len(slot): got %q, want empty", got)
	}
	if got := readSlotString([]byte{1}, 2); got != "" {
		t.Errorf("pos > len(slot): got %q, want empty", got)
	}
	// n == 0
	if got := readSlotString([]byte{0, 'a'}, 0); got != "" {
		t.Errorf("n == 0: got %q, want empty", got)
	}
	// n == 1, exact fit pos+1+n == len(slot)
	if got := readSlotString([]byte{1, 'a'}, 0); got != "a" {
		t.Errorf("exact fit n=1: got %q, want 'a'", got)
	}
	// truncated buffer: pos+1+n == len(slot)+1
	if got := readSlotString([]byte{2, 'a'}, 0); got != "" {
		t.Errorf("truncated buffer: got %q, want empty", got)
	}
	// n == BaselineMaxSampleLen (28): allowed
	exactMax := append([]byte{byte(BaselineMaxSampleLen)}, []byte(strings.Repeat("z", BaselineMaxSampleLen))...)
	if got := readSlotString(exactMax, 0); len(got) != BaselineMaxSampleLen {
		t.Errorf("n == 28: got len %d, want %d", len(got), BaselineMaxSampleLen)
	}
	// n == BaselineMaxSampleLen + 1 (29): rejected
	overMax := append([]byte{byte(BaselineMaxSampleLen + 1)}, []byte(strings.Repeat("z", BaselineMaxSampleLen+1))...)
	if got := readSlotString(overMax, 0); got != "" {
		t.Errorf("n == 29: got %q, want empty", got)
	}
}

func TestInstrumentFile_PopulatesOperandExprs(t *testing.T) {
	src := []byte(`package p

func Check(age int) bool {
	return age >= 18
}
`)
	points := []CheckPoint{
		{
			File:        "p.go",
			Package:     "p",
			NodeID:      0,
			Original:    token.GEQ,
			Replacement: token.GTR,
			CheckID:     1,
			Desc:        ">= to >",
		},
	}
	if _, _, err := instrumentFile(src, "p.go", points); err != nil {
		t.Fatalf("instrumentFile: %v", err)
	}
	if points[0].LHSExpr != "age" || points[0].RHSExpr != "18" {
		t.Fatalf("expected LHSExpr='age' RHSExpr='18', got LHS=%q RHS=%q", points[0].LHSExpr, points[0].RHSExpr)
	}
}

func TestGenerateRuntimeForPackage_ScopingGuard(t *testing.T) {
	unscoped := string(generateRuntime("repro", nil))
	if !strings.Contains(unscoped, "func _offby_pkg_ok(envKey string) bool {\n\t_ = envKey\n\treturn true\n}") {
		t.Errorf("unscoped runtime should allow all packages, got:\n%s", unscoped)
	}

	scoped := string(generateRuntimeForPackage("repro", "example.com/scoped", nil, 1))
	if !strings.Contains(scoped, `return v == "" || v == "example.com/scoped"`) {
		t.Errorf("scoped runtime should pin importPath, got:\n%s", scoped)
	}
}

func TestReadCallBound(t *testing.T) {
	// No call exponent bytes -> minimum bound 2.
	if got := readCallBound(make([]byte, BaselineCallExpOffset)); got != 2 {
		t.Errorf("no exponent bytes: got %d, want 2", got)
	}
	// Truncated slot with 2 exponent bytes (exp 0 and exp 1 set -> bound 4).
	shortSlot := make([]byte, BaselineCallExpOffset+2)
	shortSlot[BaselineCallExpOffset+0] = 1
	shortSlot[BaselineCallExpOffset+1] = 1
	if got := readCallBound(shortSlot); got != 4 {
		t.Errorf("exp 1 set: got %d, want 4", got)
	}
	// Full slot with exp 3 set -> bound 16.
	fullSlot := make([]byte, BaselineSlotSize)
	fullSlot[BaselineCallExpOffset+3] = 1
	if got := readCallBound(fullSlot); got != 16 {
		t.Errorf("exp 3 set: got %d, want 16", got)
	}
	// Exact max exponent 49 -> bound 1<<50.
	maxSlot := make([]byte, BaselineSlotSize)
	maxSlot[BaselineCallExpOffset+BaselineCallExpCount-1] = 1
	if got := readCallBound(maxSlot); got != uint64(1)<<50 {
		t.Errorf("exp 49 set: got %d, want %d", got, uint64(1)<<50)
	}
}

func TestParseBaselineSites(t *testing.T) {
	if got := ParseBaselineSites(nil); got != nil {
		t.Fatalf("nil data: got %v, want nil", got)
	}
	// Exercise every validation boundary: <5 parts, bad id/0/-1, bad kind/-1/3, bad line/-1, empty identity.
	invalidOnly := strings.Join([]string{
		"",
		"short\tline",
		"abc\t1\tTestA\ta_test.go\t10",
		"0\t1\tTestA\ta_test.go\t10",
		"-1\t1\tTestA\ta_test.go\t10",
		"1\tx\tTestA\ta_test.go\t10",
		"1\t-1\tTestA\ta_test.go\t10",
		"1\t3\tTestA\ta_test.go\t10",
		"1\t1\tTestA\ta_test.go\tx",
		"1\t1\tTestA\ta_test.go\t-1",
		"1\t1\t\t\t0",
		"1\t1\t\ta_test.go\t0",
		"1\t1\t\t\t10",
	}, "\n")
	if got := ParseBaselineSites([]byte(invalidOnly)); got != nil {
		t.Fatalf("expected nil when all records invalid, got %v", got)
	}

	raw := strings.Join([]string{
		// ID 1: first (kind 0), initial LT (kind 1), refined LT (kind 1), and same-site GT (kind 2) -> deduped to 1 site!
		"1\t0\tTestOldFirst\t/repo/a_test.go\t5",
		"1\t1\tTestInitialLT\t/repo/a_test.go\t10",
		"1\t1\tTestRefinedLT\t/repo/a_test.go\t14",
		"1\t2\tTestRefinedLT\t/repo/a_test.go\t14",
		// ID 2: distinct LT and GT sites -> preserved in [LT, GT] order, ignoring kind 0!
		"2\t0\tTestFirstIgnored\t/repo/b_test.go\t1",
		"2\t1\tTestMinor\t/repo/b_test.go\t12",
		"2\t2\tTestSenior\t/repo/b_test.go\t28",
		// ID 3: NaN-only (kind 0 only) -> falls back to first site!
		"3\t0\tTestNaN\t/repo/nan_test.go\t9",
		// ID 4: test name with line == 0 (exact >= 0 boundary) + file-only without test name
		"4\t1\tTestLineZero\t\t0",
		"4\t2\t\t/repo/fileonly_test.go\t33",
	}, "\r\n") + "\r\n"

	got := ParseBaselineSites([]byte(raw))
	want1 := []TestSite{{Test: "TestRefinedLT", File: "/repo/a_test.go", Line: 14}}
	if !reflect.DeepEqual(got[1], want1) {
		t.Errorf("ID 1: got %+v, want %+v", got[1], want1)
	}
	want2 := []TestSite{
		{Test: "TestMinor", File: "/repo/b_test.go", Line: 12},
		{Test: "TestSenior", File: "/repo/b_test.go", Line: 28},
	}
	if !reflect.DeepEqual(got[2], want2) {
		t.Errorf("ID 2: got %+v, want %+v", got[2], want2)
	}
	want3 := []TestSite{{Test: "TestNaN", File: "/repo/nan_test.go", Line: 9}}
	if !reflect.DeepEqual(got[3], want3) {
		t.Errorf("ID 3: got %+v, want %+v", got[3], want3)
	}
	want4 := []TestSite{
		{Test: "TestLineZero", File: "", Line: 0},
		{Test: "", File: "/repo/fileonly_test.go", Line: 33},
	}
	if !reflect.DeepEqual(got[4], want4) {
		t.Errorf("ID 4: got %+v, want %+v", got[4], want4)
	}
}
