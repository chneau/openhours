package openhours

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/bits"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	minutesPerWeek = 10080
	secondsPerWeek = minutesPerWeek * 60
	hasMonotonic   = 1 << 63
	nsecShift      = 30
	nsecMask       = (1 << nsecShift) - 1
	internalToUnix = -62135596800

	// wallToInternal converts the packed wall-clock seconds field (seconds since
	// 1885-01-01, used when the monotonic bit is set) into the internal epoch
	// (seconds since year 1). It mirrors time's own wallToInternal.
	wallToInternal = (1884*365 + 1884/4 - 1884/100 + 1884/400) * 86400
)

type timeRepr struct {
	wall uint64
	ext  int64
	loc  *time.Location
}

var (
	internMu        sync.RWMutex
	internPool      = make(map[string]*OpeningHours)
	zeroDuration    time.Duration
	weekdayToDayIdx = [7]int{6, 0, 1, 2, 3, 4, 5} // Sunday (0) -> 6, Monday (1) -> 0, ...

	emptyOH      = &OpeningHours{expression: "", windows: nil}
	alwaysOpenOH = makeAlwaysOpenOH()

	// l1Sentinel seeds l1Cache so hot lookups never need a nil check. It is a
	// valid cached parse of "24/7".
	l1Sentinel = &parseSlot{expr: "24/7", oh: alwaysOpenOH, plain: true}

	// l1Cache is a small, lock-free one-slot cache of the most recently resolved
	// expression, so that hot repeated parses skip the RWMutex and hash lookup.
	// It is safe for concurrent use (atomic pointer publication). A raw
	// unsafe.Pointer (rather than atomic.Pointer) keeps the inlined load cheap.
	l1Cache unsafe.Pointer = unsafe.Pointer(l1Sentinel)

	// parseCache is a lock-free, direct-mapped cache of resolved expressions.
	// It spreads interned lookups over many slots so that a working set of
	// distinct-but-recursively-queried expressions (e.g. a cycle of schedule
	// strings) resolves without taking internMu or allocating a fresh slot on
	// every call. It stores the *same* interned pointer that internPool holds,
	// so interning identity is preserved.
	parseCache [parseCacheSize]atomic.Pointer[parseSlot]
)

const (
	parseCacheSize = 1024 // power of two
	parseCacheMask = parseCacheSize - 1
)

// mixString8 is a cheap, allocation-free hash used only to pick a slot in
// parseCache. Hash quality affects only the hit rate (collisions merely fall
// back to internPool), never correctness, since entries are verified by a full
// string comparison.
//
// It reads only the first and last 8 bytes (plus the length) of a string of
// at least 8 bytes, so the cost is constant regardless of expression length —
// a long expression hashes as fast as a short one. It is small enough to
// inline at the single call site; shorter strings use hashStringShort.
func mixString8(a, b uint64, n int) uint64 {
	const (
		mul = 0x9e3779b97f4a7c15
		mix = 0x9E3779B185EBCA87
	)
	h := (a*mix ^ bits.RotateLeft64(b, 31) ^ uint64(n)*mul)
	h ^= h >> 29
	h *= mul
	h ^= h >> 32
	return h
}

// hashStringShort hashes strings shorter than 8 bytes byte by byte.
func hashStringShort(s string) uint64 {
	const mul = 0x9e3779b97f4a7c15
	var t uint64
	for i := 0; i < len(s); i++ {
		t = t<<8 | uint64(s[i])
	}
	h := (t ^ uint64(len(s))) * mul
	h ^= h >> 32
	return h
}

// equalBytes8to63 compares n bytes at ap and bp with 8-byte loads plus an
// overlapping tail window, for 8 <= n < 64. It is small enough to inline at
// cache-probe sites, avoiding a memequal call on the many short keys.
func equalBytes8to63(ap, bp unsafe.Pointer, n int) bool {
	i := 0
	for ; i+8 <= n; i += 8 {
		if *(*uint64)(unsafe.Add(ap, i)) != *(*uint64)(unsafe.Add(bp, i)) {
			return false
		}
	}
	if i < n {
		off := n - 8
		return *(*uint64)(unsafe.Add(ap, off)) == *(*uint64)(unsafe.Add(bp, off))
	}
	return true
}

// equalBytes8to63Strings compares s and t, which must have equal lengths in
// [8, 64). It wraps equalBytes8to63 for call sites that keep the length checks
// visible for inlining.
func equalBytes8to63Strings(s, t string) bool {
	return equalBytes8to63(unsafe.Pointer(unsafe.StringData(s)), unsafe.Pointer(unsafe.StringData(t)), len(s))
}

type parseSlot struct {
	expr  string
	oh    *OpeningHours
	plain bool
}

// stringHeader mirrors the in-memory layout of a string value. It is only used
// to compare a string's data pointer and length in one typed comparison; no
// string is ever constructed or mutated through it.
type stringHeader struct {
	ptr unsafe.Pointer
	n   int
}

func makeAlwaysOpenOH() *OpeningHours {
	oh := &OpeningHours{
		expression: "24/7",
		windows:    []TimeWindow{{Start: 0, End: minutesPerWeek}},
	}
	for i := range oh.bitmask {
		oh.bitmask[i] = ^uint64(0)
	}
	return oh
}

// TimeWindow represents a minute interval [Start, End) within a week (0 to 10080 minutes).
// Monday 00:00 is minute 0, and Sunday 24:00 is minute 10080.
type TimeWindow struct {
	Start int
	End   int
}

// OpeningHours is an immutable, interval-math based evaluator for OSM opening_hours expressions.
// It supports overnight shifts, off/closed overrides, 24/7, open-ended ranges, and multi-interval rules.
type OpeningHours struct {
	// Pointer fields come first so the GC only scans this prefix; the large
	// bitmask and inline window buffer below hold no pointers.
	windows    []TimeWindow
	expression string
	// trans maps each week minute to its state and the minutes until the next
	// state change: high bit set = open, low 15 bits = delta (1..10079).
	// It is allocated only for schedules that actually have transitions, so an
	// uncached parse pays ~1.4 KB instead of ~21 KB; it is immutable once
	// published (at parse time or by the atomic lazy build).
	trans *[minutesPerWeek]uint16
	// tableState reports whether trans holds a valid per-minute transition
	// table (tableReady), will be built on first query (tableLazy), is being
	// built (tableBuilding), or cannot have one because the schedule is empty
	// or open 24/7 (tableNone). It is updated atomically so the lazy build
	// needs no sync.Once and the whole struct stays compact.
	tableState atomic.Uint32
	bitmask    [158]uint64
	// winBuf stores up to five windows inline so the common small schedule
	// needs a single allocation; windows then points into this array.
	winBuf [5]TimeWindow
}

// Parse parses an OSM opening_hours expression string and returns an *OpeningHours instance.
// If the expression is invalid or empty, it returns a safe instance with empty schedule (IsOpen = false).
// Identical expressions are interned to conserve memory.
func Parse(expression string) *OpeningHours {
	// The hot path is a single l1Cache hit by string identity; every other
	// case (equal-content value compare, the direct-mapped L2 parse cache and
	// the cold intern-pool/parse path) lives in parseCached so the L1 hit does
	// not pay for its code or argument spills.
	slot := (*parseSlot)(atomic.LoadPointer(&l1Cache))
	if *(*stringHeader)(unsafe.Pointer(&slot.expr)) == *(*stringHeader)(unsafe.Pointer(&expression)) {
		return slot.oh
	}
	return parseCached(expression, slot)
}

// parseCached resolves expressions that missed the L1 identity check. It
// first verifies the L1 slot by content, then probes the second-level
// direct-mapped cache before falling back to parseSlow.
func parseCached(expression string, slot *parseSlot) *OpeningHours {
	// The empty and "24/7" singletons are resolved in parseSlow; keeping them
	// out of the hot path avoids two string compares on every cached lookup.
	if len(slot.expr) == len(expression) {
		n := len(expression)
		// A different last byte rules out equality without touching the rest
		// of the string, which skips the full compare on a moving working set.
		if n == 0 || (slot.expr[n-1] == expression[n-1] &&
			((n >= 8 && n < 64 && equalBytes8to63Strings(slot.expr, expression)) || ((n < 8 || n >= 64) && slot.expr == expression))) {
			return slot.oh
		}
	}

	// Second-level direct-mapped cache: absorbs a working set of distinct
	// expressions that the one-slot l1Cache cannot hold, without the RWMutex or
	// the per-hit parseSlot allocation the internPool path incurs. The hash is
	// inlined and short keys are compared with direct 8-byte loads, so a
	// large-working-set hit avoids both a hash call and a memequal call.
	var h uint64
	if n := len(expression); n >= 8 {
		p := unsafe.Pointer(unsafe.StringData(expression))
		h = mixString8(*(*uint64)(p), *(*uint64)(unsafe.Add(p, n-8)), n)
	} else {
		h = hashStringShort(expression)
	}
	cslot := &parseCache[h&parseCacheMask]
	if s := cslot.Load(); s != nil && len(s.expr) == len(expression) {
		n := len(expression)
		if (n >= 8 && n < 64 && equalBytes8to63Strings(s.expr, expression)) || ((n < 8 || n >= 64) && s.expr == expression) {
			atomic.StorePointer(&l1Cache, unsafe.Pointer(s))
			return s.oh
		}
	}

	return parseSlow(expression, cslot)
}

// parseSlow holds the cold path (intern-pool probes and the actual parse). It
// is a separate function so the large `rulesBuf` scratch array no longer sizes
// Parse's stack frame on the hot cache-hit path.
func parseSlow(expression string, cslot *atomic.Pointer[parseSlot]) *OpeningHours {
	internMu.RLock()
	cached, ok := internPool[expression]
	internMu.RUnlock()
	if ok {
		ps := &parseSlot{expression, cached, isPlainJSON(expression)}
		cslot.Store(ps)
		atomic.StorePointer(&l1Cache, unsafe.Pointer(ps))
		return cached
	}

	trimmed := strings.TrimSpace(expression)

	internMu.Lock()
	defer internMu.Unlock()
	if cached, ok := internPool[expression]; ok {
		ps := &parseSlot{expression, cached, isPlainJSON(expression)}
		cslot.Store(ps)
		atomic.StorePointer(&l1Cache, unsafe.Pointer(ps))
		return cached
	}

	oh := parseExpression(expression, trimmed, true)

	internPool[expression] = oh
	ps := &parseSlot{expression, oh, isPlainJSON(expression)}
	cslot.Store(ps)
	atomic.StorePointer(&l1Cache, unsafe.Pointer(ps))
	return oh
}

func parseExpression(expression, trimmed string, buildTable bool) *OpeningHours {
	switch {
	case trimmed == "":
		return emptyOH
	case trimmed == "24/7":
		return alwaysOpenOH
	}
	// Apply each rule to the accumulated windows as it is parsed, so no
	// intermediate rule list is needed.
	var openBuf [16]TimeWindow
	openIntervals := openBuf[:0]
	var ruleBuf [16]TimeWindow

	remaining := trimmed
	for len(remaining) > 0 {
		var part string
		if idx := strings.IndexByte(remaining, ';'); idx >= 0 {
			part = remaining[:idx]
			remaining = remaining[idx+1:]
		} else {
			part = remaining
			remaining = ""
		}
		part = trimSpaceFast(part)
		if part != "" {
			rule := parseOpeningRule(part)
			if rule.DayMask > 0 && (rule.IsAllDay || rule.hasRanges()) {
				openIntervals = applyRule(openIntervals, ruleBuf[:0], &rule)
			}
		}
	}
	oh := &OpeningHours{expression: expression}
	if n := len(openIntervals); n > 0 {
		if n <= len(oh.winBuf) {
			copy(oh.winBuf[:], openIntervals)
			oh.windows = oh.winBuf[:n]
		} else {
			windows := make([]TimeWindow, n)
			copy(windows, openIntervals)
			oh.windows = windows
		}
	}
	// oh was freshly allocated (zeroed), so the bitmask can be baked in place.
	bakeBitmask(&oh.bitmask, oh.windows)
	if buildTable {
		if needsTransitionTable(oh.windows) {
			tbl := new([minutesPerWeek]uint16)
			buildTransitionTable(tbl, oh.windows)
			oh.trans = tbl
			oh.tableState.Store(tableReady)
		}
	} else {
		oh.tableState.Store(tableLazy)
	}
	return oh
}

// needsTransitionTable reports whether windows describe a schedule with at
// least one transition (i.e. neither empty nor open around the clock).
func needsTransitionTable(windows []TimeWindow) bool {
	n := len(windows)
	return n > 0 && !(n == 1 && windows[0].Start == 0 && windows[0].End == minutesPerWeek)
}

// ParseUncached parses an expression without consulting or populating the intern cache.
func ParseUncached(expression string) *OpeningHours {
	return parseExpression(expression, strings.TrimSpace(expression), false)
}

// buildTransitionTable precomputes, for every minute of the week, whether it
// is open and how many minutes remain until the next open/close transition.
// windows must be sorted, disjoint and non-overlapping; a leading window that
// starts at 0 joins a trailing window ending at 10080 into one cyclic run.
func buildTransitionTable(tbl *[minutesPerWeek]uint16, windows []TimeWindow) {
	n := len(windows)
	wrap := n > 1 && windows[0].Start == 0 && windows[n-1].End == minutesPerWeek
	const openBit = uint16(1) << 15

	// Open runs: remaining minutes until the run closes.
	for i, w := range windows {
		end := w.End
		if wrap && i == n-1 {
			end = minutesPerWeek + windows[0].End
		}
		base := uint16(end)
		for m := w.Start; m < w.End; m++ {
			tbl[m] = openBit | (base - uint16(m))
		}
	}

	// Closed gaps: minutes until the next run opens.
	for i := 0; i < n; i++ {
		gapStart := windows[i].End
		gapEnd := minutesPerWeek
		nextOpen := windows[0].Start + minutesPerWeek
		if i+1 < n {
			gapEnd = windows[i+1].Start
			nextOpen = windows[i+1].Start
		}
		base := uint16(nextOpen)
		for m := gapStart; m < gapEnd; m++ {
			tbl[m] = base - uint16(m)
		}
	}
	// Leading closed minutes before the first window wrap to that window.
	base := uint16(windows[0].Start)
	for m := 0; m < windows[0].Start; m++ {
		tbl[m] = base - uint16(m)
	}
}

// bakeBitmask sets the mask bits for windows. dst must be zeroed beforehand.
func bakeBitmask(dst *[158]uint64, windows []TimeWindow) {
	bm := dst
	for _, w := range windows {
		start := w.Start
		end := w.End
		if start < 0 {
			start = 0
		}
		if end > minutesPerWeek {
			end = minutesPerWeek
		}
		if start >= end {
			continue
		}
		startWord := start >> 6
		endWord := (end - 1) >> 6
		startBit := start & 63
		endBit := (end - 1) & 63

		if startWord == endWord {
			mask := ((uint64(1) << (endBit - startBit + 1)) - 1) << startBit
			bm[startWord] |= mask
		} else {
			bm[startWord] |= (^uint64(0)) << startBit
			for i := startWord + 1; i < endWord; i++ {
				bm[i] = ^uint64(0)
			}
			bm[endWord] |= (^uint64(0)) >> (63 - endBit)
		}
	}
}

// isPlainJSON reports whether s contains neither a backslash nor a control
// character, i.e. whether it would survive a JSON string round-trip verbatim.
// It is evaluated once per unique parsed expression.
func isPlainJSON(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c < 0x20 {
			return false
		}
	}
	return true
}

// Raw returns the raw expression string.
func (oh *OpeningHours) Raw() string {
	if oh == nil {
		return ""
	}
	return oh.expression
}

// String returns the raw expression string.
func (oh *OpeningHours) String() string {
	if oh == nil {
		return ""
	}
	return oh.expression
}

// Windows returns a copy of the disjoint time windows (in week minutes) that comprise the schedule.
func (oh *OpeningHours) Windows() []TimeWindow {
	if oh == nil || len(oh.windows) == 0 {
		return nil
	}
	return slices.Clone(oh.windows)
}

// hasOpenMinute reports whether the week minute (0..10079) is inside the
// bitmask. The index is invariant-bounded (week minutes are always in range),
// so the raw load avoids the array bounds check on the hottest path.
func (oh *OpeningHours) hasOpenMinute(wm uint) bool {
	word := *(*uint64)(unsafe.Add(unsafe.Pointer(&oh.bitmask), (wm>>6)<<3))
	return word&(uint64(1)<<(wm&63)) != 0
}

// IsOpen returns true if the specified time is within opening hours.
func (oh *OpeningHours) IsOpen(t time.Time) bool {
	// No empty-window guard: an empty schedule has an all-zero bitmask, so the
	// bit test below already returns false.
	if oh == nil {
		return false
	}
	tt := (*timeRepr)(unsafe.Pointer(&t))
	if (tt.loc == nil || tt.loc == time.UTC) && tt.wall&hasMonotonic == 0 {
		// Go's internal epoch (year 1) aligns with the week, so the
		// internal seconds alone carry the weekday: no unix offset or
		// +4320 correction is needed.
		if ext := tt.ext; ext >= 0 {
			u := uint64(ext)
			// The two divisions are independent, so they issue in parallel;
			// subtracting a multiple of 10080 replaces the dependent modulo.
			return oh.hasOpenMinute(uint(u/60 - (u/secondsPerWeek)*minutesPerWeek))
		}
	}
	return oh.isOpenSlow(t)
}

// isOpenSlow handles monotonic, pre-year-1 and non-UTC instants so that the
// common path above stays small enough to inline into callers.
//
//go:noinline
func (oh *OpeningHours) isOpenSlow(t time.Time) bool {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	if tt.loc != nil && tt.loc != time.UTC {
		return oh.hasOpenMinute(uint(timeToWeekMinuteNonUTC(t)))
	}
	if tt.wall&hasMonotonic != 0 {
		return oh.isOpenMonotonic(t)
	}
	return oh.isOpenNegative(tt.ext)
}

//go:noinline
func (oh *OpeningHours) isOpenNonUTC(t time.Time) bool {
	return oh.hasOpenMinute(uint(timeToWeekMinuteNonUTC(t)))
}

//go:noinline
func (oh *OpeningHours) isOpenMonotonic(t time.Time) bool {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	unixSec := int64(tt.wall<<1>>(nsecShift+1)) + internalToUnix
	if unixSec >= 0 {
		return oh.hasOpenMinute(uint((uint64(unixSec)/60 + 4320) % minutesPerWeek))
	}
	weekMin := int((unixSec/60 + 4320) % minutesPerWeek)
	if weekMin < 0 {
		weekMin += minutesPerWeek
	}
	return oh.hasOpenMinute(uint(weekMin))
}

// isOpenNegative handles pre-year-1 UTC instants on the cold path.
func (oh *OpeningHours) isOpenNegative(ext int64) bool {
	weekMin := int((ext / 60) % minutesPerWeek)
	if weekMin < 0 {
		weekMin += minutesPerWeek
	}
	return oh.hasOpenMinute(uint(weekMin))
}

func timeToWeekMinuteNonUTC(t time.Time) int {
	hour, min, _ := t.Clock()
	day := weekdayToDayIdx[t.Weekday()]
	return day*1440 + hour*60 + min
}

// Match returns true if the time t is within opening hours.
func (oh *OpeningHours) Match(t time.Time) bool {
	return oh.IsOpen(t)
}

// GetCurrentShiftEnd returns the end time of the current open shift if open at t,
// or nil if currently closed, or nil if open 24/7 (infinite open).
func (oh *OpeningHours) GetCurrentShiftEnd(t time.Time) *time.Time {
	// tableState is tableNone for both the empty and always-open schedules,
	// both of which have no finite shift end.
	if oh == nil || !oh.ensureTable() {
		return nil
	}

	min, sec, nsec, ok := getWeekMinuteFast(t)
	if !ok {
		var subMinute time.Duration
		min, subMinute = getWeekMinuteSlow(t)
		sec, nsec = int64(subMinute/time.Second), int64(subMinute%time.Second)
	}
	e := oh.transition(min)
	if e&openMinuteBit == 0 {
		return nil
	}
	diffMin := int64(e &^ openMinuteBit)
	dur := time.Duration(diffMin*60-sec)*time.Second - time.Duration(nsec)
	nt, ok := addWholeSeconds(t, dur)
	if !ok {
		nt = addDurationSlow(nt, dur)
	}
	return &nt
}

// GetTimeToOpen returns the duration until the next opening window starting from `from`.
// If currently open, returns 0. If never opens, returns nil.
func (oh *OpeningHours) GetTimeToOpen(from time.Time) *time.Duration {
	d, ok := oh.getTimeToOpen(from)
	if !ok {
		return nil
	}
	if d == 0 {
		return &zeroDuration
	}
	return &d
}

// TimeToOpen returns the duration until the next opening window starting from `from`,
// and a boolean indicating whether the location ever opens. If currently open, duration is 0.
// This is a zero-allocation value method.
func (oh *OpeningHours) TimeToOpen(from time.Time) (time.Duration, bool) {
	return oh.getTimeToOpen(from)
}

func (oh *OpeningHours) getTimeToOpen(from time.Time) (time.Duration, bool) {
	if oh == nil {
		return 0, false
	}
	if oh.tableState.Load() != tableReady {
		return oh.getTimeToOpenSlow(from)
	}
	t, sec, nsec, ok := getWeekMinuteFast(from)
	if !ok {
		return oh.getTimeToOpenSlow(from)
	}
	e := oh.transition(t)
	if e&openMinuteBit != 0 {
		return 0, true
	}
	return time.Duration(int64(e)*60-sec)*time.Second - time.Duration(nsec), true
}

// getTimeToOpenSlow handles lazy tables and non-fast instants. Keeping it out
// of line leaves the common path free of calls, so nothing is spilled there.
//
//go:noinline
func (oh *OpeningHours) getTimeToOpenSlow(from time.Time) (time.Duration, bool) {
	if !oh.ensureTable() {
		if len(oh.windows) == 0 {
			return 0, false
		}
		return 0, true
	}
	t, subMinute := getWeekMinuteSlow(from)
	e := oh.transition(t)
	if e&openMinuteBit != 0 {
		return 0, true
	}
	return time.Duration(e)*time.Minute - subMinute, true
}

// GetTimeToOpenForDuration returns the wait duration from `from` until an opening window
// that is at least `duration` long begins (or 0 if currently open and remaining continuous slot >= duration).
// Returns nil if no single opening window in the schedule is long enough.
func (oh *OpeningHours) GetTimeToOpenForDuration(from time.Time, duration time.Duration) *time.Duration {
	d, ok := oh.getTimeToOpenForDuration(from, duration)
	if !ok {
		return nil
	}
	if d == 0 {
		return &zeroDuration
	}
	return &d
}

// TimeToOpenForDuration returns the wait duration from `from` until an opening window
// of at least `duration` begins, and a boolean indicating if such a window exists.
// This is a zero-allocation value method.
func (oh *OpeningHours) TimeToOpenForDuration(from time.Time, duration time.Duration) (time.Duration, bool) {
	d, _, _, ok := oh.getWait(from, duration)
	return d, ok
}

func (oh *OpeningHours) getTimeToOpenForDuration(from time.Time, duration time.Duration) (time.Duration, bool) {
	d, _, _, ok := oh.getWait(from, duration)
	return d, ok
}

// getWait is the shared core of getTimeToOpenForDuration and WhenTime. Besides
// the wait duration it returns shiftSec, the whole-second shift from `from` to
// the target minute boundary, and fast, which reports that `from` took the
// common non-monotonic UTC path (so WhenTime may place the result directly on
// that boundary without a duration conversion).
func (oh *OpeningHours) getWait(from time.Time, duration time.Duration) (d time.Duration, shiftSec int64, fast bool, ok bool) {
	if oh == nil {
		return 0, 0, false, false
	}
	if oh.tableState.Load() != tableReady {
		return oh.getWaitSlow(from, duration)
	}
	const weekDuration = time.Duration(minutesPerWeek) * time.Minute
	// Reject duration <= 0 (already open) and duration > one week (never
	// serviced) with a single unsigned comparison on the hot path.
	if uint64(duration-1) >= uint64(weekDuration) {
		return 0, 0, false, duration <= 0
	}
	t, sec, nsec, ok := getWeekMinuteFast(from)
	if !ok {
		return oh.getWaitSlow(from, duration)
	}
	d, shiftSec, ok = waitForDuration(oh.trans, t, sec, nsec, duration)
	return d, shiftSec, true, ok
}

// getWaitSlow handles lazy tables, non-fast instants and out-of-range
// durations.
//
//go:noinline
func (oh *OpeningHours) getWaitSlow(from time.Time, duration time.Duration) (d time.Duration, shiftSec int64, fast bool, ok bool) {
	const weekDuration = time.Duration(minutesPerWeek) * time.Minute
	if !oh.ensureTable() {
		if len(oh.windows) == 0 {
			return 0, 0, false, false
		}
		// Any non-empty schedule without a table is always open; a duration
		// of at most a week (including non-positive ones) is always serviced.
		return 0, 0, false, duration <= weekDuration
	}
	if uint64(duration-1) >= uint64(weekDuration) {
		return 0, 0, false, duration <= 0
	}
	t, subMinute := getWeekMinuteSlow(from)
	sec := int64(subMinute / time.Second)
	nsec := int64(subMinute % time.Second)
	d, shiftSec, ok = waitForDuration(oh.trans, t, sec, nsec, duration)
	return d, shiftSec, false, ok
}

// waitForDuration walks the transition table until it finds an opening run at
// least `duration` long and returns the wait duration plus the whole-second
// shift to the target minute boundary. It has no calls, so it is a leaf
// function with no stack frame.
func waitForDuration(tbl *[minutesPerWeek]uint16, t int, sec, nsec int64, duration time.Duration) (d time.Duration, shiftSec int64, ok bool) {
	cur := t
	elapsed := 0
	if e := tableLookup(tbl, cur); e&openMinuteBit != 0 {
		rem := int64(e &^ openMinuteBit)
		if time.Duration(rem)*time.Minute-time.Duration(sec)*time.Second-time.Duration(nsec) >= duration {
			return 0, 0, true
		}
		cur += int(rem)
		if cur >= minutesPerWeek {
			cur -= minutesPerWeek
		}
		elapsed = int(rem)
	}

	// Jump from transition to transition through the table until one full week
	// has been traversed. The first long-enough run gives the earliest start.
	for elapsed < minutesPerWeek {
		// cur is always a closed minute here, so the table entry is the
		// positive number of minutes until the next opening.
		startDelta := int(tableLookup(tbl, cur))
		start := cur + startDelta
		if start >= minutesPerWeek {
			start -= minutesPerWeek
		}
		runLen := int(tableLookup(tbl, start) &^ openMinuteBit)
		if time.Duration(runLen)*time.Minute >= duration {
			waitMin := start - t
			if waitMin <= 0 {
				waitMin += minutesPerWeek
			}
			shiftSec = int64(waitMin)*60 - sec
			return time.Duration(shiftSec)*time.Second - time.Duration(nsec), shiftSec, true
		}
		elapsed += startDelta + runLen
		cur = start + runLen
		if cur >= minutesPerWeek {
			cur -= minutesPerWeek
		}
	}
	return 0, 0, false
}

// tableLookup reads week minute t from a transition table.
func tableLookup(tbl *[minutesPerWeek]uint16, t int) uint16 {
	return *(*uint16)(unsafe.Add(unsafe.Pointer(tbl), uintptr(t)<<1))
}

// When returns the time `from` + wait duration when `duration` can be continuously serviced during open hours,
// or nil if it never fits.
func (oh *OpeningHours) When(from time.Time, duration time.Duration) *time.Time {
	t, ok := oh.WhenTime(from, duration)
	if !ok {
		return nil
	}
	return &t
}

// WhenTime returns the time `from` + wait duration when `duration` can be continuously serviced during open hours,
// and a boolean indicating success. It does not allocate memory on the heap.
func (oh *OpeningHours) WhenTime(from time.Time, duration time.Duration) (time.Time, bool) {
	var d time.Duration
	var shiftSec int64
	var fast, ok, resolved bool
	// Resolve the common case here instead of paying getWait's frame around
	// the table walk.
	if oh != nil && oh.tableState.Load() == tableReady {
		const weekDuration = time.Duration(minutesPerWeek) * time.Minute
		if uint64(duration-1) < uint64(weekDuration) {
			if t, sec, nsec, fastMinute := getWeekMinuteFast(from); fastMinute {
				d, shiftSec, ok = waitForDuration(oh.trans, t, sec, nsec, duration)
				fast, resolved = true, true
			}
		}
	}
	if !resolved {
		d, shiftSec, fast, ok = oh.getWait(from, duration)
	}
	if !ok {
		return time.Time{}, false
	}
	if d == 0 {
		return from, true
	}
	// The wait ends on an exact minute boundary, so on the fast path the
	// result's nsec is zero and its ext seconds simply shift by shiftSec.
	if fast {
		tt := (*timeRepr)(unsafe.Pointer(&from))
		if ext := tt.ext; ext <= maxInt64Minutes {
			tt.ext = ext + shiftSec
			tt.wall = 0
			return from, true
		}
	}
	nt, ok := addWholeSeconds(from, d)
	if !ok {
		nt = addDurationSlow(nt, d)
	}
	return nt, true
}

// NextDur returns whether currently open, and the duration until state changes (shift ends or opens).
func (oh *OpeningHours) NextDur(t time.Time) (bool, time.Duration) {
	if oh == nil {
		return false, 0
	}
	if oh.tableState.Load() != tableReady {
		return oh.nextDurSlow(t)
	}
	min, sec, nsec, ok := getWeekMinuteFast(t)
	if !ok {
		return oh.nextDurSlow(t)
	}
	e := oh.transition(min)
	dur := time.Duration(int64(e&^openMinuteBit)*60-sec)*time.Second - time.Duration(nsec)
	return e&openMinuteBit != 0, dur
}

// nextDurSlow handles lazy tables and non-fast instants.
//
//go:noinline
func (oh *OpeningHours) nextDurSlow(t time.Time) (bool, time.Duration) {
	if !oh.ensureTable() {
		if len(oh.windows) == 0 {
			return false, 0
		}
		return true, time.Duration(minutesPerWeek) * time.Minute
	}
	min, subMinute := getWeekMinuteSlow(t)
	e := oh.transition(min)
	dur := time.Duration(e&^openMinuteBit)*time.Minute - subMinute
	return e&openMinuteBit != 0, dur
}

// NextDate returns whether currently open, and the time when the status changes.
func (oh *OpeningHours) NextDate(t time.Time) (bool, time.Time) {
	if oh == nil {
		return false, t
	}
	if oh.tableState.Load() == tableReady {
		// Common case: a non-monotonic UTC instant at or after year 1. The next
		// state change is always on a minute boundary, so the sub-minute part
		// cancels exactly and the result has nsec == 0; skipping the generic
		// duration addition avoids its division by 1e9 and saturation path.
		tt := (*timeRepr)(unsafe.Pointer(&t))
		if (tt.loc == nil || tt.loc == time.UTC) && tt.wall&hasMonotonic == 0 {
			if ext := tt.ext; ext >= 0 && ext <= maxInt64Minutes {
				u := uint64(ext)
				q := u / 60
				e := oh.transition(int(q - (u/secondsPerWeek)*minutesPerWeek))
				rem := uint64(e &^ openMinuteBit)
				tt.ext = ext + int64(rem*60) - int64(u-q*60)
				tt.wall = 0
				return e&openMinuteBit != 0, t
			}
		}
	}
	return oh.nextDateSlow(t)
}

// nextDateSlow handles lazy tables and non-fast instants.
//
//go:noinline
func (oh *OpeningHours) nextDateSlow(t time.Time) (bool, time.Time) {
	if oh.ensureTable() {
		min, subMinute := getWeekMinuteSlow(t)
		e := oh.transition(min)
		dur := time.Duration(e&^openMinuteBit)*time.Minute - subMinute
		nt, ok := addWholeSeconds(t, dur)
		if !ok {
			nt = addDurationSlow(nt, dur)
		}
		return e&openMinuteBit != 0, nt
	}
	isOpen, dur := oh.NextDur(t)
	nt, ok := addWholeSeconds(t, dur)
	if !ok {
		nt = addDurationSlow(nt, dur)
	}
	return isOpen, nt
}

const openMinuteBit = uint16(1) << 15

// maxInt64Minutes bounds the ext seconds for which NextDate's direct
// minute-boundary addition cannot overflow int64 (one full week is 604800 s).
const maxInt64Minutes = int64(1<<63 - 1 - minutesPerWeek*60)

// ensureTable builds the transition table on first use for uncached schedules.
func (oh *OpeningHours) ensureTable() bool {
	switch oh.tableState.Load() {
	case tableReady:
		return true
	case tableLazy:
		return oh.ensureLazyTable()
	}
	return false
}

//go:noinline
func (oh *OpeningHours) ensureLazyTable() bool {
	for {
		switch st := oh.tableState.Load(); st {
		case tableReady:
			return true
		case tableNone:
			return false
		case tableLazy:
			if !oh.tableState.CompareAndSwap(tableLazy, tableBuilding) {
				continue
			}
			built := needsTransitionTable(oh.windows)
			if built {
				tbl := new([minutesPerWeek]uint16)
				buildTransitionTable(tbl, oh.windows)
				oh.trans = tbl
			}
			if built {
				oh.tableState.Store(tableReady)
			} else {
				oh.tableState.Store(tableNone)
			}
			return built
		default: // tableBuilding: another goroutine is publishing the table.
			runtime.Gosched()
		}
	}
}

// transition returns the precomputed table entry for week minute t.
func (oh *OpeningHours) transition(t int) uint16 {
	return tableLookup(oh.trans, t)
}

// MarshalJSON serializes OpeningHours as a JSON string with its expression.
func (oh *OpeningHours) MarshalJSON() ([]byte, error) {
	if oh == nil {
		return []byte("null"), nil
	}
	return json.Marshal(oh.expression)
}

// UnmarshalJSON deserializes OpeningHours from a JSON string, without going
// through encoding/json's reflection-based dispatch in the decode path.
func (oh *OpeningHours) UnmarshalJSON(data []byte) error {
	expr, err := decodeExpression(data)
	if err != nil {
		return err
	}
	// Copy the interned instance's immutable fields by value rather than
	// assigning *oh = *Parse(expr) so a whole-struct copy never has to be
	// reasoned about.
	p := Parse(expr)
	oh.expression = p.expression
	oh.windows = p.windows
	st := p.tableState.Load()
	oh.tableState.Store(st)
	oh.bitmask = p.bitmask
	if st == tableReady {
		oh.trans = p.trans
	}
	return nil
}

// DecodeJSON parses a JSON string of an opening_hours expression and returns the
// corresponding *OpeningHours (a shared, interned instance — not a copy). It is a
// dependency-free, reflection-free decode entry point: the common plain-string
// case resolves through the lock-free L1 cache with zero allocations, and escaped
// JSON strings are handled by a small hand-rolled scanner instead of
// encoding/json.
func DecodeJSON(data []byte) (*OpeningHours, error) {
	if n := len(data); n >= 2 && data[0] == '"' && data[n-1] == '"' {
		inner := data[1 : n-1]
		// If a cached expression equals the raw bytes *and* is itself known to
		// be escape-free, then those raw bytes contain no backslash and no
		// control character: a backslash in the bytes could not equal the
		// escape-free expression, so unescaping is provably a no-op and the
		// decode result is exactly that cached expression. Checking the cache
		// first therefore skips the escape scan on the hot repeated-decode path.
		if slot := (*parseSlot)(atomic.LoadPointer(&l1Cache)); slot.plain {
			s := slot.expr
			n := len(s)
			if n == len(inner) {
				equal := true
				if n >= 32 && n < 64 {
					// Compare the first 32 bytes and overlapping 8-byte windows
					// from the end without a loop or memequal call.
					sp := unsafe.Pointer(unsafe.StringData(s))
					bp := unsafe.Pointer(unsafe.SliceData(inner))
					diff := *(*uint64)(sp) ^ *(*uint64)(bp)
					diff |= *(*uint64)(unsafe.Add(sp, 8)) ^ *(*uint64)(unsafe.Add(bp, 8))
					diff |= *(*uint64)(unsafe.Add(sp, 16)) ^ *(*uint64)(unsafe.Add(bp, 16))
					diff |= *(*uint64)(unsafe.Add(sp, 24)) ^ *(*uint64)(unsafe.Add(bp, 24))
					off := n - 8
					diff |= *(*uint64)(unsafe.Add(sp, off)) ^ *(*uint64)(unsafe.Add(bp, off))
					if n > 40 {
						off = n - 16
						diff |= *(*uint64)(unsafe.Add(sp, off)) ^ *(*uint64)(unsafe.Add(bp, off))
					}
					if n > 48 {
						off = n - 24
						diff |= *(*uint64)(unsafe.Add(sp, off)) ^ *(*uint64)(unsafe.Add(bp, off))
					}
					if n > 56 {
						off = n - 32
						diff |= *(*uint64)(unsafe.Add(sp, off)) ^ *(*uint64)(unsafe.Add(bp, off))
					}
					equal = diff == 0
				} else if n < 64 {
					if n >= 8 {
						sp := unsafe.Pointer(unsafe.StringData(s))
						bp := unsafe.Pointer(unsafe.SliceData(inner))
						i := 0
						for ; i+8 <= n; i += 8 {
							if *(*uint64)(unsafe.Add(sp, i)) != *(*uint64)(unsafe.Add(bp, i)) {
								equal = false
								break
							}
						}
						if equal && i < n {
							off := n - 8
							if *(*uint64)(unsafe.Add(sp, off)) != *(*uint64)(unsafe.Add(bp, off)) {
								equal = false
							}
						}
					} else {
						for i := 0; i < n; i++ {
							if s[i] != inner[i] {
								equal = false
								break
							}
						}
					}
				} else if stringEqualsBytes(s, inner) {
					equal = true
				} else {
					equal = false
				}
				if equal {
					return slot.oh, nil
				}
			}
		}
	}
	return decodeJSONSlow(data)
}

// decodeJSONSlow handles JSON decodes that miss the escape-free L1 cache hit,
// including escaped strings and malformed input.
func decodeJSONSlow(data []byte) (*OpeningHours, error) {
	if n := len(data); n >= 2 && data[0] == '"' && data[n-1] == '"' {
		inner := data[1 : n-1]
		if !hasJSONEscape(inner) {
			return Parse(string(inner)), nil
		}
	}
	expr, err := decodeExpression(data)
	if err != nil {
		return nil, err
	}
	return Parse(expr), nil
}

// decodeExpression validates that data is a JSON string and returns the decoded
// opening_hours expression, handling the standard JSON escapes. It performs no
// reflection and does not route through encoding/json.
func decodeExpression(data []byte) (string, error) {
	n := len(data)
	if n < 2 || data[0] != '"' {
		return "", errNotJSONString
	}
	// Fast path: a plain quoted string with no escapes.
	inner := data[1:]
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' || c < 0x20 {
			return decodeEscaped(data)
		}
		if c == '"' {
			if i == len(inner)-1 {
				return string(data[1 : n-1]), nil
			}
			return "", errNotJSONString
		}
	}
	return "", errNotJSONString
}

var (
	errNotJSONString         = errors.New("openhours: invalid character looking for beginning of value")
	errInvalidUnicode        = errors.New("openhours: invalid unicode escape")
	errInvalidEscape         = errors.New("openhours: invalid escape")
	errInvalidControlChar    = errors.New("openhours: invalid control character")
	errUnexpectedEOFInString = errors.New("openhours: unexpected end of JSON input")
)

// hasJSONEscape reports whether raw string content contains a backslash or a
// control character, i.e. input that needs JSON unescaping. It scans 8 bytes at
// a time using SWAR tricks (no per-byte branches) and falls back to a scalar
// loop for the tail.
func hasJSONEscape(s []byte) bool {
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
	)
	i := 0
	for ; i+8 <= len(s); i += 8 {
		v := binary.LittleEndian.Uint64(s[i : i+8])
		// Any byte < 0x20 (control char)?
		if (v-0x2020202020202020)&^v&hi != 0 {
			return true
		}
		// Any byte == '\\' (0x5C)?
		x := v ^ 0x5C5C5C5C5C5C5C5C
		if (x-lo)&^x&hi != 0 {
			return true
		}
	}
	for ; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c < 0x20 {
			return true
		}
	}
	return false
}

// stringEqualsBytes compares a string against a byte slice without allocating.
// It only reads the string's backing memory (never writes) and never retains the
// byte slice, so the read-only view is safe.
func stringEqualsBytes(s string, b []byte) bool {
	if len(s) != len(b) {
		return false
	}
	if len(b) == 0 {
		return true
	}
	// Compare via a read-only string view of b so the equality test lowers to
	// runtime.memequal (SIMD on amd64) instead of a scalar byte loop.
	return s == unsafe.String(unsafe.SliceData(b), len(b))
}

// decodeEscaped unescapes a JSON string that contains backslash escapes.
func decodeEscaped(data []byte) (string, error) {
	n := len(data)
	if n < 2 || data[0] != '"' {
		return "", errNotJSONString
	}
	buf := make([]byte, 0, n-1)
	i := 1
	for i < n {
		c := data[i]
		switch {
		case c == '"':
			return string(buf), nil
		case c == '\\':
			if i+1 >= n {
				return "", errUnexpectedEOFInString
			}
			e := data[i+1]
			switch e {
			case '"', '\\', '/':
				buf = append(buf, e)
				i += 2
			case 'b':
				buf = append(buf, '\b')
				i += 2
			case 'f':
				buf = append(buf, '\f')
				i += 2
			case 'n':
				buf = append(buf, '\n')
				i += 2
			case 'r':
				buf = append(buf, '\r')
				i += 2
			case 't':
				buf = append(buf, '\t')
				i += 2
			case 'u':
				if i+6 > n {
					return "", errUnexpectedEOFInString
				}
				r, ok := decodeHex4(data[i+2 : i+6])
				if !ok {
					return "", errInvalidUnicode
				}
				if r <= 0x7F {
					buf = append(buf, byte(r))
				} else {
					var enc [4]byte
					m := utf8.EncodeRune(enc[:], r)
					buf = append(buf, enc[:m]...)
				}
				i += 6
			default:
				return "", errInvalidEscape
			}
		case c < 0x20:
			return "", errInvalidControlChar
		default:
			buf = append(buf, c)
			i++
		}
	}
	return "", errUnexpectedEOFInString
}

func decodeHex4(b []byte) (rune, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var r rune
	for _, c := range b {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	// Reject UTF-16 surrogate halves without a pair and out-of-range values.
	if r >= 0xD800 && r <= 0xDFFF {
		return 0, false
	}
	if r > 0x10FFFF {
		return 0, false
	}
	return r, true
}

// addDuration is a drop-in replacement for t.Add(d) that operates on the raw
// time representation. It reproduces the standard library's algorithm exactly
// (including its monotonic-clock retention and saturation behaviour) while
// removing the extra call into time.addSec and the 24-byte Time copy that the
// stdlib's Add pays on every NextDate/When result. Instants that carry a
// monotonic clock reading are rare here and take the addDurationMono path.
func addDuration(t time.Time, d time.Duration) time.Time {
	if nt, ok := addWholeSeconds(t, d); ok {
		return nt
	}
	return addDurationSlow(t, d)
}

// addWholeSeconds handles the common non-monotonic, whole-second instant and
// whole-second duration case in place, changing only the ext seconds field.
// It saturates on overflow exactly like time's addSec. It is small enough to
// inline into NextDate/WhenTime so the hot path pays no call.
func addWholeSeconds(t time.Time, d time.Duration) (time.Time, bool) {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	if tt.wall != 0 || d%1e9 != 0 {
		return t, false
	}
	dsec := int64(d / 1e9)
	sum := tt.ext + dsec
	if (sum > tt.ext) == (dsec > 0) {
		tt.ext = sum
	} else if dsec > 0 {
		tt.ext = 1<<63 - 1
	} else {
		tt.ext = -(1<<63 - 1)
	}
	return t, true
}

// addDurationSlow handles monotonic instants and sub-second wall/duration
// combinations. It reproduces time.Time.Add bit-for-bit.
func addDurationSlow(t time.Time, d time.Duration) time.Time {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	if tt.wall&hasMonotonic != 0 {
		return addDurationMono(t, d)
	}
	// time.Time.Add, sub-second part: fold d's nanoseconds into wall's nsec field.
	dsec := int64(d / 1e9)
	nsec := int32(tt.wall&nsecMask) + int32(d%1e9)
	if nsec >= 1e9 {
		dsec++
		nsec -= 1e9
	} else if nsec < 0 {
		dsec--
		nsec += 1e9
	}
	tt.wall = tt.wall&^nsecMask | uint64(nsec)
	// Without a monotonic reading, time.Time.addSec just additively stores into
	// ext, and the subsequent monotonic refinement is skipped.
	tt.ext = addDurOverflow(tt.ext, dsec)
	return t
}

// addDurationMono handles instants that carry a monotonic clock reading.
func addDurationMono(t time.Time, d time.Duration) time.Time {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	dsec := int64(d / 1e9)
	nsec := int32(tt.wall&nsecMask) + int32(d%1e9)
	if nsec >= 1e9 {
		dsec++
		nsec -= 1e9
	} else if nsec < 0 {
		dsec--
		nsec += 1e9
	}
	tt.wall = tt.wall&^nsecMask | uint64(nsec)

	// time.Time.addSec(dsec).
	seconds := int64(tt.wall<<1>>(nsecShift+1)) + dsec
	if 0 <= seconds && seconds <= 1<<33-1 {
		tt.wall = tt.wall&nsecMask | uint64(seconds)<<nsecShift | hasMonotonic
	} else {
		// stripMono: the packed seconds field overflowed, move to ext.
		tt.ext = wallToInternal + int64(tt.wall<<1>>(nsecShift+1))
		tt.wall &= nsecMask
		tt.ext = addDurOverflow(tt.ext, dsec)
	}

	if tt.wall&hasMonotonic != 0 {
		te := tt.ext + int64(d)
		if d < 0 && te > tt.ext || d > 0 && te < tt.ext {
			// Monotonic reading out of range; degrade to wall-only.
			tt.ext = wallToInternal + int64(tt.wall<<1>>(nsecShift+1))
			tt.wall &= nsecMask
		} else {
			tt.ext = te
		}
	}
	return t
}

// addDurOverflow mirrors time's saturating add of ext and d.
func addDurOverflow(ext, d int64) int64 {
	sum := ext + d
	if (sum > ext) == (d > 0) {
		return sum
	}
	if d > 0 {
		return 1<<63 - 1
	}
	return -(1<<63 - 1)
}

// getWeekMinuteFast returns the minute within the week (Monday 00:00 == 0),
// the whole second within that minute and the sub-second remainder of dt for
// the common non-monotonic UTC instant at or after year 1. Splitting out the
// second and nanosecond lets callers fold the scale into their final duration
// arithmetic (one multiply instead of two). It is small enough to inline into
// every query hot path, avoiding the call/frame of the full dispatcher. ok is
// false for monotonic, pre-year-1 and non-UTC instants.
func getWeekMinuteFast(dt time.Time) (min int, sec int64, nsec int64, ok bool) {
	tt := (*timeRepr)(unsafe.Pointer(&dt))
	if (tt.loc == nil || tt.loc == time.UTC) && tt.wall&hasMonotonic == 0 {
		if ext := tt.ext; ext >= 0 {
			u := uint64(ext)
			q := u / 60
			return int(q - (u/secondsPerWeek)*minutesPerWeek), int64(u - q*60), int64(tt.wall), true
		}
	}
	return 0, 0, 0, false
}

// getWeekMinuteSlow handles monotonic, pre-year-1 and non-UTC instants.
func getWeekMinuteSlow(dt time.Time) (int, time.Duration) {
	tt := (*timeRepr)(unsafe.Pointer(&dt))
	if (tt.loc == nil || tt.loc == time.UTC) && tt.wall&hasMonotonic == 0 {
		// Non-monotonic UTC reaches here only when ext < 0 (pre-year-1).
		return getWeekMinuteNegative(tt.ext, int64(tt.wall))
	}
	if tt.loc != nil && tt.loc != time.UTC {
		return getWeekMinuteNonUTC(dt)
	}
	nsec := int64(tt.wall & nsecMask)
	unixSec := int64(tt.wall<<1>>(nsecShift+1)) + internalToUnix
	if unixSec >= 0 {
		u := uint64(unixSec)
		q := u / 60
		return int((q + 4320) % minutesPerWeek), time.Duration(u-q*60)*time.Second + time.Duration(nsec)
	}
	return getWeekMinuteNegativeUnix(unixSec, nsec)
}

func getWeekMinuteNegative(ext, nsec int64) (int, time.Duration) {
	q := ext / 60
	weekMin := int(q % minutesPerWeek)
	if weekMin < 0 {
		weekMin += minutesPerWeek
	}
	return weekMin, time.Duration(ext-q*60)*time.Second + time.Duration(nsec)
}

func getWeekMinuteNegativeUnix(unixSec, nsec int64) (int, time.Duration) {
	q := unixSec / 60
	weekMin := int((q + 4320) % minutesPerWeek)
	if weekMin < 0 {
		weekMin += minutesPerWeek
	}
	return weekMin, time.Duration(unixSec-q*60)*time.Second + time.Duration(nsec)
}

func getWeekMinuteNonUTC(dt time.Time) (int, time.Duration) {
	hour, min, sec := dt.Clock()
	day := weekdayToDayIdx[dt.Weekday()]
	subMinute := time.Duration(sec)*time.Second + time.Duration(dt.Nanosecond())
	return day*1440 + hour*60 + min, subMinute
}

const (
	tableNone uint32 = iota
	tableReady
	tableLazy
	tableBuilding
)

type timeRange struct {
	StartMin  int16
	EndMin    int16
	DayOffset int8
}

type openingRule struct {
	DayMask     uint8
	IsOff       bool
	IsAllDay    bool
	NumRanges   uint8
	TimeRanges  [4]timeRange
	ExtraRanges []timeRange
}

func (r *openingRule) addRange(tr timeRange) {
	if r.NumRanges < 4 {
		r.TimeRanges[r.NumRanges] = tr
		r.NumRanges++
	} else {
		r.ExtraRanges = append(r.ExtraRanges, tr)
	}
}

func (r *openingRule) hasRanges() bool {
	return r.NumRanges > 0 || len(r.ExtraRanges) > 0
}

func hasSuffixFold(s, suffix string) bool {
	if len(s) < len(suffix) {
		return false
	}
	s = s[len(s)-len(suffix):]
	for i := 0; i < len(suffix); i++ {
		c1 := s[i]
		c2 := suffix[i]
		if c1 != c2 {
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c2 >= 'A' && c2 <= 'Z' {
				c2 += 'a' - 'A'
			}
			if c1 != c2 {
				return false
			}
		}
	}
	return true
}

func equalFoldASCII(s, target string) bool {
	if len(s) != len(target) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c1 := s[i]
		c2 := target[i]
		if c1 != c2 {
			if c1 >= 'A' && c1 <= 'Z' {
				c1 += 'a' - 'A'
			}
			if c2 >= 'A' && c2 <= 'Z' {
				c2 += 'a' - 'A'
			}
			if c1 != c2 {
				return false
			}
		}
	}
	return true
}

func parseOpeningRule(ruleString string) openingRule {
	var rule openingRule

	if hasSuffixFold(ruleString, " off") {
		rule.IsOff = true
		ruleString = trimSpaceFast(ruleString[:len(ruleString)-4])
	} else if hasSuffixFold(ruleString, " closed") {
		rule.IsOff = true
		ruleString = trimSpaceFast(ruleString[:len(ruleString)-7])
	} else if hasSuffixFold(ruleString, " open") {
		ruleString = trimSpaceFast(ruleString[:len(ruleString)-5])
	} else if equalFoldASCII(ruleString, "off") || equalFoldASCII(ruleString, "closed") {
		rule.IsOff = true
		rule.DayMask = 0x7F
		rule.IsAllDay = true
		return rule
	} else if equalFoldASCII(ruleString, "open") || ruleString == "24/7" {
		rule.DayMask = 0x7F
		rule.IsAllDay = true
		return rule
	}

	ruleString = trimSpaceFast(ruleString)
	if ruleString == "" {
		return rule
	}

	// Find the first ASCII digit which begins the time specification
	digitIdx := -1
	for i := 0; i < len(ruleString); i++ {
		if ruleString[i] >= '0' && ruleString[i] <= '9' {
			digitIdx = i
			break
		}
	}

	var dayPart, timePart string
	if digitIdx >= 0 {
		dayPart = trimSpaceFast(ruleString[:digitIdx])
		timePart = trimSpaceFast(ruleString[digitIdx:])
	} else {
		dayPart = ruleString
		timePart = ""
	}

	if dayPart != "" {
		dayMask := parseDayMask(dayPart)
		if dayMask == 0 {
			return rule
		}
		rule.DayMask = uint8(dayMask)
	} else {
		rule.DayMask = 0x7F // All 7 days
	}

	if timePart != "" {
		parseTimesToRule(timePart, &rule)
		rule.IsAllDay = false
	} else {
		rule.IsAllDay = true
	}

	return rule
}

func parseDayMask(dayPart string) int {
	mask := 0
	remaining := dayPart
	for len(remaining) > 0 {
		var group string
		if idx := strings.IndexByte(remaining, ','); idx >= 0 {
			group = remaining[:idx]
			remaining = remaining[idx+1:]
		} else {
			group = remaining
			remaining = ""
		}
		group = trimSpaceFast(group)
		if group == "" {
			continue
		}
		if dashIdx := strings.IndexByte(group, '-'); dashIdx >= 0 {
			rangePart1 := trimSpaceFast(group[:dashIdx])
			rangePart2 := trimSpaceFast(group[dashIdx+1:])
			start := dayToIndex(rangePart1)
			end := dayToIndex(rangePart2)
			if start != -1 && end != -1 {
				for curr := start; ; curr = (curr + 1) % 7 {
					mask |= (1 << curr)
					if curr == end {
						break
					}
				}
			} else {
				return 0
			}
		} else {
			idx := dayToIndex(group)
			if idx != -1 {
				mask |= (1 << idx)
			} else {
				return 0
			}
		}
	}
	return mask
}

func trimSpaceFast(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

func dayToIndex(s string) int {
	s = trimSpaceFast(s)
	if len(s) < 2 {
		return -1
	}
	c0 := s[0] | 0x20
	c1 := s[1] | 0x20
	pair := (uint16(c0) << 8) | uint16(c1)

	switch pair {
	case ('m' << 8) | 'o':
		if len(s) == 2 || equalFoldASCII(s, "mon") || equalFoldASCII(s, "monday") {
			return 0
		}
	case ('t' << 8) | 'u':
		if len(s) == 2 || equalFoldASCII(s, "tue") || equalFoldASCII(s, "tues") || equalFoldASCII(s, "tuesday") {
			return 1
		}
	case ('w' << 8) | 'e':
		if len(s) == 2 || equalFoldASCII(s, "wed") || equalFoldASCII(s, "wednesday") {
			return 2
		}
	case ('t' << 8) | 'h':
		if len(s) == 2 || equalFoldASCII(s, "thu") || equalFoldASCII(s, "thur") || equalFoldASCII(s, "thurs") || equalFoldASCII(s, "thursday") {
			return 3
		}
	case ('f' << 8) | 'r':
		if len(s) == 2 || equalFoldASCII(s, "fri") || equalFoldASCII(s, "friday") {
			return 4
		}
	case ('s' << 8) | 'a':
		if len(s) == 2 || equalFoldASCII(s, "sat") || equalFoldASCII(s, "saturday") {
			return 5
		}
	case ('s' << 8) | 'u':
		if len(s) == 2 || equalFoldASCII(s, "sun") || equalFoldASCII(s, "sunday") {
			return 6
		}
	}
	return -1
}

func parseTimesToRule(timePart string, rule *openingRule) {
	remaining := timePart
	for len(remaining) > 0 {
		var group string
		if idx := strings.IndexByte(remaining, ','); idx >= 0 {
			group = remaining[:idx]
			remaining = remaining[idx+1:]
		} else {
			group = remaining
			remaining = ""
		}
		group = trimSpaceFast(group)
		if group == "" {
			continue
		}
		if group == "24/7" || group == "00:00-24:00" || group == "00:00-00:00" {
			rule.addRange(timeRange{StartMin: 0, EndMin: 1440, DayOffset: 0})
		} else if dashIdx := strings.IndexByte(group, '-'); dashIdx >= 0 {
			part1 := group[:dashIdx]
			part2 := group[dashIdx+1:]
			s, ok1 := tryParseTimeMin(part1)
			e, ok2 := tryParseTimeMin(part2)
			if ok1 && ok2 {
				if s == 0 && e == 0 {
					rule.addRange(timeRange{StartMin: 0, EndMin: 1440, DayOffset: 0})
				} else if s < e {
					rule.addRange(timeRange{StartMin: int16(s), EndMin: int16(e), DayOffset: 0})
				} else if s > e {
					rule.addRange(timeRange{StartMin: int16(s), EndMin: 1440, DayOffset: 0})
					rule.addRange(timeRange{StartMin: 0, EndMin: int16(e), DayOffset: 1})
				}
			}
		} else if strings.HasSuffix(group, "+") {
			sOnly, ok := tryParseTimeMin(group[:len(group)-1])
			if ok {
				rule.addRange(timeRange{StartMin: int16(sOnly), EndMin: 1440, DayOffset: 0})
			}
		}
	}
}

func tryParseTimeMin(s string) (int, bool) {
	s = trimSpaceFast(s)
	if s == "24:00" {
		return 1440, true
	}
	n := len(s)
	// Fast path for standard "HH:MM" (5 bytes)
	if n == 5 && s[2] == ':' {
		h0, h1, m0, m1 := s[0]-'0', s[1]-'0', s[3]-'0', s[4]-'0'
		if h0 < 10 && h1 < 10 && m0 < 10 && m1 < 10 {
			h := int(h0*10 + h1)
			m := int(m0*10 + m1)
			if h < 24 && m < 60 {
				return h*60 + m, true
			}
		}
		return 0, false
	}
	// Fast path for standard "H:MM" (4 bytes)
	if n == 4 && s[1] == ':' {
		h0, m0, m1 := s[0]-'0', s[2]-'0', s[3]-'0'
		if h0 < 10 && m0 < 10 && m1 < 10 {
			m := int(m0*10 + m1)
			if m < 60 {
				return int(h0)*60 + m, true
			}
		}
		return 0, false
	}

	colonIdx := strings.IndexByte(s, ':')
	if colonIdx < 1 || colonIdx >= len(s)-1 {
		return 0, false
	}
	h, ok1 := parseTwoDigits(s[:colonIdx])
	m, ok2 := parseTwoDigits(s[colonIdx+1:])
	if ok1 && ok2 && h >= 0 && h < 24 && m >= 0 && m < 60 {
		return h*60 + m, true
	}
	return 0, false
}

func parseTwoDigits(s string) (int, bool) {
	s = trimSpaceFast(s)
	switch len(s) {
	case 1:
		if s[0] >= '0' && s[0] <= '9' {
			return int(s[0] - '0'), true
		}
	case 2:
		c0, c1 := s[0], s[1]
		if c0 >= '0' && c0 <= '9' && c1 >= '0' && c1 <= '9' {
			return int(c0-'0')*10 + int(c1-'0'), true
		}
	}
	return 0, false
}

// applyRule expands one parsed rule into week-minute windows in ruleWindows
// and applies it to the accumulated openIntervals (appending and merging, or
// subtracting for off rules). The returned slice is sorted and disjoint.
func applyRule(openIntervals, ruleWindows []TimeWindow, rule *openingRule) []TimeWindow {
	sorted := true
	add := func(w TimeWindow) {
		if n := len(ruleWindows); n > 0 && w.Start < ruleWindows[n-1].Start {
			sorted = false
		}
		ruleWindows = append(ruleWindows, w)
	}
	for day := 0; day < 7; day++ {
		if (rule.DayMask & (1 << day)) == 0 {
			continue
		}

		if rule.IsAllDay {
			dayOffset := day * 1440
			add(TimeWindow{Start: dayOffset, End: dayOffset + 1440})
		} else {
			n := int(rule.NumRanges)
			if n > 4 {
				n = 4
			}
			for k := 0; k < n; k++ {
				tr := rule.TimeRanges[k]
				targetDay := (day + int(tr.DayOffset)) % 7
				dayOffset := targetDay * 1440
				add(TimeWindow{
					Start: dayOffset + int(tr.StartMin),
					End:   dayOffset + int(tr.EndMin),
				})
			}
			for _, tr := range rule.ExtraRanges {
				targetDay := (day + int(tr.DayOffset)) % 7
				dayOffset := targetDay * 1440
				add(TimeWindow{
					Start: dayOffset + int(tr.StartMin),
					End:   dayOffset + int(tr.EndMin),
				})
			}
		}
	}

	if !rule.IsOff {
		// openIntervals is always sorted, so when this rule's windows are
		// generated in order and do not precede them, the concatenation is
		// already sorted and merge can skip the sort pass.
		if sorted && (len(openIntervals) == 0 || openIntervals[len(openIntervals)-1].Start <= ruleWindows[0].Start) {
			openIntervals = append(openIntervals, ruleWindows...)
			return mergeSortedWindowsInPlace(openIntervals)
		}
		openIntervals = append(openIntervals, ruleWindows...)
		return mergeWindowsInPlace(openIntervals)
	}
	return subtractWindowsInPlace(openIntervals, ruleWindows)
}

// bakeRules expands a list of parsed rules into the final window slice.
func bakeRules(rules []openingRule) []TimeWindow {
	var openBuf [32]TimeWindow
	openIntervals := openBuf[:0]
	var ruleBuf [16]TimeWindow
	for i := range rules {
		openIntervals = applyRule(openIntervals, ruleBuf[:0], &rules[i])
	}
	if len(openIntervals) == 0 {
		return nil
	}
	res := make([]TimeWindow, len(openIntervals))
	copy(res, openIntervals)
	return res
}

func sortWindows(intervals []TimeWindow) {
	for i := 1; i < len(intervals); i++ {
		for j := i; j > 0 && intervals[j].Start < intervals[j-1].Start; j-- {
			intervals[j], intervals[j-1] = intervals[j-1], intervals[j]
		}
	}
}

func mergeWindowsInPlace(intervals []TimeWindow) []TimeWindow {
	if len(intervals) <= 1 {
		return intervals
	}
	sortWindows(intervals)
	return mergeSortedWindowsInPlace(intervals)
}

// mergeSortedWindowsInPlace merges a slice already sorted by Start.
func mergeSortedWindowsInPlace(intervals []TimeWindow) []TimeWindow {
	wIdx := 0
	for i := 1; i < len(intervals); i++ {
		curr := intervals[i]
		if curr.Start <= intervals[wIdx].End {
			if curr.End > intervals[wIdx].End {
				intervals[wIdx].End = curr.End
			}
		} else {
			wIdx++
			intervals[wIdx] = curr
		}
	}
	return intervals[:wIdx+1]
}

func subtractWindowsInPlace(source []TimeWindow, subtrahends []TimeWindow) []TimeWindow {
	subs := mergeWindowsInPlace(subtrahends)

	var nextBuf [32]TimeWindow
	for _, sub := range subs {
		nextCount := 0
		for _, s := range source {
			if sub.Start >= s.End || sub.End <= s.Start {
				if nextCount < len(nextBuf) {
					nextBuf[nextCount] = s
					nextCount++
				}
			} else {
				if sub.Start > s.Start && nextCount < len(nextBuf) {
					nextBuf[nextCount] = TimeWindow{Start: s.Start, End: sub.Start}
					nextCount++
				}
				if sub.End < s.End && nextCount < len(nextBuf) {
					nextBuf[nextCount] = TimeWindow{Start: sub.End, End: s.End}
					nextCount++
				}
			}
		}
		source = append(source[:0], nextBuf[:nextCount]...)
	}
	return source
}
