package linter

import (
	"slices"
	"strconv"
	"strings"
)

const (
	// BaselineHeaderSize is the byte offset where per-ID slots begin in v2 baseline files.
	// Bytes 0..3 hold the magic [2, 'O', 'F', 'B']; byte 4 is a write-once poison flag
	// set to non-zero if any runtime WriteAt fails; bytes 5..7 are reserved.
	BaselineHeaderSize = 8
	BaselineMagicSize  = 4
	// BaselinePoisonOffset is the header byte offset set to non-zero on I/O write failure.
	BaselinePoisonOffset = 4
	// BaselineSlotSize is the fixed byte size reserved per 1-based CheckID in v2 baseline files.
	BaselineSlotSize     = 192
	BaselineSampleOffset = 8
	BaselineMaxSampleLen = 28
	// BaselineCallExpOffset is the byte offset within a slot where 50 write-once power-of-2
	// call-count exponent markers (k = 0..49 for 2^k observed calls) are stored.
	BaselineCallExpOffset = 128
	BaselineCallExpCount  = 50

	baselineMagicV1 = 1
	baselineMagicV2 = 2
)

const (
	baselineSlotByteReached  = 0
	baselineSlotByteBoundary = 1
	baselineSlotByteLT       = 2
	baselineSlotByteGT       = 3
	baselineSlotByteVaryLHS  = 4
	baselineSlotByteVaryRHS  = 5
)

// TestSite identifies a test function and source line in *_test.go that
// exercised an ordered comparison without hitting its equality boundary.
type TestSite struct {
	Test string `json:"test,omitempty"`
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
}

// BaselineHit captures runtime telemetry observed for one check point during VerifyBaseline.
type BaselineHit struct {
	Reached     bool
	BoundaryHit bool       // ordered comparison observed a == b (or constant ordered check had LHS == RHS)
	SawLT       bool       // ordered comparison observed a < b
	SawGT       bool       // ordered comparison observed a > b
	VaryLHS     bool       // ordered comparison observed >= 2 distinct LHS values
	VaryRHS     bool       // ordered comparison observed >= 2 distinct RHS values
	CallBound   uint64     // strict power-of-2 upper bound on total baseline executions of this site
	LTA         string     // formatted LHS of closest observed a < b sample
	LTB         string     // formatted RHS of closest observed a < b sample
	GTA         string     // formatted LHS of closest observed a > b sample
	GTB         string     // formatted RHS of closest observed a > b sample
	Sites       []TestSite // test call sites that produced the closest non-boundary samples
}

// ParseBaselineHits decodes a baseline hit file written by offby_runtime.go.
func ParseBaselineHits(data []byte) (map[int]bool, map[int]BaselineHit) {
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] == baselineMagicV1 {
		reached := make(map[int]bool)
		for id := 1; id < len(data); id++ {
			if data[id] != 0 {
				reached[id] = true
			}
		}
		return reached, nil
	}
	if len(data) < BaselineMagicSize || data[0] != baselineMagicV2 || data[1] != 'O' || data[2] != 'F' || data[3] != 'B' {
		return nil, nil
	}
	if len(data) > BaselinePoisonOffset && data[BaselinePoisonOffset] != 0 {
		return nil, nil
	}

	reached := make(map[int]bool)
	hits := make(map[int]BaselineHit)
	for id := 1; ; id++ {
		off := BaselineHeaderSize + (id-1)*BaselineSlotSize
		if off >= len(data) {
			break
		}
		end := min(len(data), off+BaselineSlotSize)
		slot := data[off:end]
		if slot[baselineSlotByteReached] == 0 {
			continue
		}
		hit := BaselineHit{
			Reached:     true,
			BoundaryHit: slotFlag(slot, baselineSlotByteBoundary),
			SawLT:       slotFlag(slot, baselineSlotByteLT),
			SawGT:       slotFlag(slot, baselineSlotByteGT),
			VaryLHS:     slotFlag(slot, baselineSlotByteVaryLHS),
			VaryRHS:     slotFlag(slot, baselineSlotByteVaryRHS),
			CallBound:   readCallBound(slot),
			LTA:         readSlotString(slot, BaselineSampleOffset),
			LTB:         readSlotString(slot, BaselineSampleOffset+29),
			GTA:         readSlotString(slot, BaselineSampleOffset+58),
			GTB:         readSlotString(slot, BaselineSampleOffset+87),
		}
		reached[id] = true
		hits[id] = hit
	}
	return reached, hits
}

func slotFlag(slot []byte, idx int) bool {
	return idx < len(slot) && slot[idx] != 0
}

func readCallBound(slot []byte) uint64 {
	var bound uint64 = 2
	limit := min(len(slot), BaselineCallExpOffset+BaselineCallExpCount)
	for pos := BaselineCallExpOffset; pos < limit; pos++ {
		if slot[pos] != 0 {
			exp := pos - BaselineCallExpOffset
			bound = uint64(1) << (exp + 1)
		}
	}
	return bound
}

func readSlotString(slot []byte, pos int) string {
	if pos >= len(slot) {
		return ""
	}
	n := int(slot[pos])
	if n > BaselineMaxSampleLen || pos+1+n > len(slot) {
		return ""
	}
	return string(slot[pos+1 : pos+1+n])
}

// ParseBaselineSites decodes an append-only baseline sample call-site file
// written by offby_runtime.go. Each line has the tab-separated format:
//
//	<checkID>\t<kind:0=first|1=lt|2=gt>\t<test>\t<file>\t<line>
//
// For each check ID, the latest call site recorded for LT and GT samples is
// retained (falling back to the first observed call site when neither LT nor
// GT matched, e.g. NaN-only float comparisons), deduplicated in order.
func ParseBaselineSites(data []byte) map[int][]TestSite {
	if len(data) == 0 {
		return nil
	}
	type slotSites struct {
		first    TestSite
		hasFirst bool
		lt       TestSite
		hasLT    bool
		gt       TestSite
		hasGT    bool
	}
	byID := make(map[int]*slotSites)
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			continue
		}
		id, err := strconv.Atoi(parts[0])
		if err != nil || id <= 0 {
			continue
		}
		kind, err := strconv.Atoi(parts[1])
		if err != nil || kind < 0 || kind > 2 {
			continue
		}
		lineNum, err := strconv.Atoi(parts[4])
		if err != nil || lineNum < 0 {
			continue
		}
		site := TestSite{
			Test: parts[2],
			File: parts[3],
			Line: lineNum,
		}
		if site.Test == "" && (site.File == "" || site.Line == 0) {
			continue
		}
		entry := byID[id]
		if entry == nil {
			entry = &slotSites{}
			byID[id] = entry
		}
		switch kind {
		case 0:
			entry.first = site
			entry.hasFirst = true
		case 1:
			entry.lt = site
			entry.hasLT = true
		default:
			entry.gt = site
			entry.hasGT = true
		}
	}
	if len(byID) == 0 {
		return nil
	}
	out := make(map[int][]TestSite, len(byID))
	for id, entry := range byID {
		var sites []TestSite
		addUnique := func(s TestSite) {
			if slices.Contains(sites, s) {
				return
			}
			sites = append(sites, s)
		}
		if entry.hasLT {
			addUnique(entry.lt)
		}
		if entry.hasGT {
			addUnique(entry.gt)
		}
		if len(sites) == 0 && entry.hasFirst {
			addUnique(entry.first)
		}
		out[id] = sites
	}
	return out
}
