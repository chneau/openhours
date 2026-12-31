package openhours

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/bits"
	"runtime"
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
	weekdayToDayIdx = [7]int{6, 0, 1, 2, 3, 4, 5} // Sunday (0) -> 6, Monday (1) -> 0, ...

	// emptyBitmask and allOpenBitmask are shared immutable masks for the two
	// singleton schedules, so their zero-allocation fast paths never need the
	// lazy bitmask build.
	emptyBitmask   bitmask
	allOpenBitmask = func() (bm bitmask) {
		for i := range bm {
			bm[i] = 1
		}
		return bm
	}()

	emptyOH      = makeEmptyOH()
	alwaysOpenOH = makeAlwaysOpenOH()

	// l1Sentinel seeds l1Cache so hot lookups never need a nil check. It is a
	// valid cached parse of "24/7".
	l1Sentinel = &parseSlot{expr: "24/7", oh: alwaysOpenOH, json: `"24/7"`}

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
	expr string
	oh   *OpeningHours
	// json is the canonical quoted JSON string for expr when expr is plain
	// (no quote, backslash or control byte), or empty otherwise. DecodeJSON
	// can then validate length and both quote bytes as part of one direct
	// content comparison against the input bytes.
	json string
}

// stringHeader mirrors the in-memory layout of a string value. It is only used
// to compare a string's data pointer and length in one typed comparison; no
// string is ever constructed or mutated through it.
type stringHeader struct {
	ptr unsafe.Pointer
	n   int
}

func makeEmptyOH() *OpeningHours {
	oh := &OpeningHours{expression: ""}
	oh.bm.Store(&emptyBitmask)
	return oh
}

func makeAlwaysOpenOH() *OpeningHours {
	oh := &OpeningHours{expression: "24/7"}
	oh.state.Store(1) // one inline window, tableNone state
	oh.winBuf[0] = compactWindow{0, minutesPerWeek}
	oh.bm.Store(&allOpenBitmask)
	return oh
}

// TimeWindow represents a minute interval [Start, End) within a week (0 to 10080 minutes).
// Monday 00:00 is minute 0, and Sunday 24:00 is minute 10080.
type TimeWindow struct {
	Start int
	End   int
}

// bitmask is the week mask (one byte per week minute). A byte per minute keeps
// the whole 10 KB mask in L1 and lets a query test it with a single indexed
// load instead of a word shift plus bit test; transition tables dominate the
// per-schedule allocation anyway.
type bitmask [minutesPerWeek]uint8

// transitionTable is the per-week-minute query table. See OpeningHours.trans
// for the packed layout.
type transitionTable [minutesPerWeek]uint32

// inlineWindowCap is the number of compact windows stored inline in an
// OpeningHours without a heap slice. Compact windows require week minutes to
// fit in uint16 (they always do; the parser clamps to the week). Five covers
// a full Monday-Friday range (one window per day) while keeping the whole
// object in the 64-byte size class.
const inlineWindowCap = 5

type compactWindow struct {
	start uint16
	end   uint16
}

// OpeningHours is an immutable, interval-math based evaluator for OSM opening_hours expressions.
// It supports overnight shifts, off/closed overrides, 24/7, open-ended ranges, and multi-interval rules.
type OpeningHours struct {
	// Pointer fields come first so the GC only scans this prefix.
	// extra points at the first window of a heap-allocated slice when the
	// schedule has more than inlineWindowCap windows (nil otherwise); nwin
	// then holds that slice's length. Keeping a single word here instead of a
	// full slice header shrinks the object to one size class.
	extra      *TimeWindow
	expression string
	// bm holds the week bitmask. It is published eagerly for cached parses and
	// atomically on first query for uncached ones; a nil pointer means the
	// mask has not been built yet (or, together with tableNone, a zero-value
	// OpeningHours). Moving the 1.2 KB mask out of the struct keeps a lazily
	// compiled parse object tiny.
	bm atomic.Pointer[bitmask]
	// trans maps each week minute to its state and the minutes until the next
	// state change: bit 15 set = open, bits 0..14 = delta (1..10080), and for
	// closed minutes bits 16..31 = length of the next opening run. Packing the
	// next run length into the same word lets waitForDuration skip the second
	// table lookup per candidate run. It is allocated only for schedules that
	// actually have transitions; immutable once published. A single atomic load
	// both checks readiness and yields the table for query paths.
	trans atomic.Pointer[transitionTable]
	// state packs the transition-table lifecycle in its high bits and the
	// window count in its low 16 bits. A ready table has the sign bit set so
	// hot paths test readiness with a single sign test; the remaining states
	// are tableNone, tableLazy (built on first query) and tableBuilding (a
	// concurrent goroutine is publishing the table), updated atomically.
	state atomic.Uint32
	// Schedules with at most inlineWindowCap windows keep them inline in
	// winBuf (extra stays nil); otherwise extra points at the slice and the
	// packed state still holds the window count.
	winBuf [inlineWindowCap]compactWindow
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
		ps := makeParseSlot(expression, cached)
		cslot.Store(ps)
		atomic.StorePointer(&l1Cache, unsafe.Pointer(ps))
		return cached
	}

	trimmed := trimSpaceUnicodeFast(expression)

	internMu.Lock()
	defer internMu.Unlock()
	if cached, ok := internPool[expression]; ok {
		ps := makeParseSlot(expression, cached)
		cslot.Store(ps)
		atomic.StorePointer(&l1Cache, unsafe.Pointer(ps))
		return cached
	}

	oh := parseExpression(expression, trimmed, true)

	internPool[expression] = oh
	ps := makeParseSlot(expression, oh)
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
	var openBuf [8]TimeWindow
	openIntervals := openBuf[:0]

	remaining := trimmed
	needsTrim := false
	for len(remaining) > 0 {
		var part string
		if idx := strings.IndexByte(remaining, ';'); idx >= 0 {
			part = remaining[:idx]
			remaining = remaining[idx+1:]
			needsTrim = true
		} else {
			part = remaining
			remaining = ""
		}
		if needsTrim {
			part = trimSpaceFast(part)
		}
		if part != "" {
			rule := parseOpeningRule(part)
			if rule.DayMask > 0 && (rule.IsAllDay || rule.hasRanges()) {
				openIntervals = applyRule(openIntervals, &rule)
			}
		}
	}
	oh := &OpeningHours{expression: expression}
	nwin := uint32(len(openIntervals))
	if nwin > 0 {
		compact := int(nwin) <= inlineWindowCap
		if compact {
			for i, w := range openIntervals {
				if uint(w.Start) > 0xffff || uint(w.End) > 0xffff {
					compact = false
					break
				}
				oh.winBuf[i] = compactWindow{uint16(w.Start), uint16(w.End)}
			}
		}
		if !compact {
			windows := make([]TimeWindow, nwin)
			copy(windows, openIntervals)
			oh.extra = unsafe.SliceData(windows)
		}
	}
	if buildTable {
		// Cached parses are queried immediately: bake the mask now.
		bm := new(bitmask)
		bakeBitmask(bm, openIntervals)
		oh.bm.Store(bm)
		if needsTransitionTable(openIntervals) {
			tbl := new(transitionTable)
			buildTransitionTable(tbl, openIntervals)
			oh.trans.Store(tbl)
			oh.state.Store(tableReadyBit | nwin)
		} else {
			oh.state.Store(nwin)
		}
	} else {
		// Uncached parses defer both the mask and the transition table to the
		// first query so cold parsing only allocates the small object itself.
		oh.state.Store(tableLazy | nwin)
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
	trimmed := expression
	if n := len(trimmed); n > 0 {
		if c := trimmed[0]; c <= ' ' || c >= 0x7f {
			trimmed = strings.TrimSpace(trimmed)
		} else if c := trimmed[n-1]; c <= ' ' || c >= 0x7f {
			trimmed = strings.TrimSpace(trimmed)
		}
	}
	if oh := parseUncachedSingleRange(expression, trimmed); oh != nil {
		return oh
	}
	return parseExpression(expression, trimmed, false)
}

// parseUncachedSingleRange recognizes the common "<days> HH:MM-HH:MM" form
// with one non-wrapping time range and fills the compact windows directly in
// the object, skipping the generic rule/window pipeline. It returns nil for
// anything outside that strict form so the regular parser handles it.
func parseUncachedSingleRange(expression, trimmed string) *OpeningHours {
	digitIdx := -1
	n := len(trimmed)
	if n >= 8 {
		// Find the first digit a word at a time. Bytes are XORed with '0' so
		// digits land in 0..9; adding 0x76 sets a byte's high bit exactly when
		// it is not a digit (input bytes are known ASCII when the top bits are
		// clear, so no byte addition carries into the next byte).
		const high = uint64(0x8080808080808080)
		const sevens = uint64(0x7676767676767676)
		const zeros = uint64(0x3030303030303030)
		p := unsafe.Pointer(unsafe.StringData(trimmed))
		i := 0
		for ; i+8 <= n; i += 8 {
			v := *(*uint64)(unsafe.Add(p, i))
			if v&high != 0 {
				break
			}
			x := v ^ zeros
			dm := ^((x + sevens) | x) & high
			if dm != 0 {
				digitIdx = i + bits.TrailingZeros64(dm)>>3
				break
			}
		}
		if digitIdx < 0 {
			for ; i < n; i++ {
				if c := trimmed[i]; c >= '0' && c <= '9' {
					digitIdx = i
					break
				}
			}
		}
	} else {
		for i := range n {
			if c := trimmed[i]; c >= '0' && c <= '9' {
				digitIdx = i
				break
			}
		}
	}
	if digitIdx <= 0 {
		return nil
	}
	if n-digitIdx != 11 {
		return nil
	}
	// Validate and parse the fixed-width "HH:MM-HH:MM" form with two 8-byte
	// loads. The separator bytes are masked out of the digit checks and
	// checked in the same loads; the remaining masked bytes are (c ^ '0') for
	// each digit, which must all be <= 9.
	tp := unsafe.Add(unsafe.Pointer(unsafe.StringData(trimmed)), digitIdx)
	w0 := *(*uint64)(tp)
	w1 := *(*uint64)(unsafe.Add(tp, 3))
	const sepMask = uint64(0x0000ff0000ff0000)
	const sep0 = uint64(':')<<16 | uint64('-')<<40
	const sep1 = uint64('-')<<16 | uint64(':')<<40
	if w0&sepMask != sep0 || w1&sepMask != sep1 {
		return nil
	}
	const digitMask = uint64(0xffff00ffff00ffff)
	const asciiZero = uint64(0x3030303030303030)
	const highBits = uint64(0x8080808080808080)
	const highSeven = uint64(0x7676767676767676)
	x0 := (w0 ^ asciiZero) & digitMask
	x1 := (w1 ^ asciiZero) & digitMask
	if ((x0+highSeven)|x0|(x1+highSeven)|x1)&highBits != 0 {
		return nil
	}
	// x0 holds the start hour/minute and end hour digit pairs at bytes
	// 0/1, 3/4 and 6/7. Multiply all tens bytes by 10 and add the adjacent
	// ones bytes in parallel (each lane stays below 100, so no lane carries).
	tens := x0 & 0x00ff0000ff0000ff
	ones := (x0 & 0xff00ff00ff00ff00) >> 8
	vals := tens*10 + ones
	emv := (x1 >> 48) & 0xffff
	sh := int(vals & 0xff)
	sm := int((vals >> 24) & 0xff)
	eh := int((vals >> 48) & 0xff)
	em := int(emv&0xff)*10 + int(emv>>8)
	if sh >= 24 || sm >= 60 || eh >= 24 || em >= 60 {
		return nil
	}
	s := sh*60 + sm
	e := eh*60 + em
	if s >= e {
		return nil
	}
	// trimmed has no leading whitespace left (ParseUncached trimmed it or
	// verified printable ASCII ends), so only trailing blanks need removing.
	dayEnd := digitIdx
	for dayEnd > 0 && (trimmed[dayEnd-1] == ' ' || trimmed[dayEnd-1] == '\t') {
		dayEnd--
	}
	dayPart := trimmed[:dayEnd]
	var dayMask int
	if len(dayPart) == 5 && dayPart[2] == '-' {
		start := dayTwo(dayPart[:2])
		end := dayTwo(dayPart[3:])
		if uint(start) > 6 || uint(end) > 6 {
			return nil
		}
		dayMask = int(dayRangeMasks[start][end])
	} else {
		dayMask = parseDayMask(dayPart)
	}
	if dayMask == 0 {
		return nil
	}
	nwin := bits.OnesCount8(uint8(dayMask))
	if nwin > inlineWindowCap {
		return nil
	}
	oh := &OpeningHours{expression: expression}
	// Store the single day range compactly: winBuf[0] holds the minute range
	// within a day and the state carries the day mask. Queries that need
	// expanded week windows (or a transition table) expand it on demand, so
	// this path writes one entry instead of looping over the open days.
	oh.winBuf[0] = compactWindow{uint16(s), uint16(e)}
	oh.state.Store(tableLazy | compactRangeBit | uint32(dayMask)<<dayMaskShift | uint32(nwin))
	return oh
}

// buildTransitionTable precomputes, for every minute of the week, whether it
// is open and how many minutes remain until the next open/close transition.
// For closed minutes it also stores the length of the upcoming opening run in
// the high 16 bits. windows must be sorted, disjoint and non-overlapping; a
// leading window that starts at 0 joins a trailing window ending at 10080 into
// one cyclic run.
func buildTransitionTable(tbl *transitionTable, windows []TimeWindow) {
	n := len(windows)
	wrap := n > 1 && windows[0].Start == 0 && windows[n-1].End == minutesPerWeek

	// Open runs: remaining minutes until the run closes.
	for i, w := range windows {
		end := w.End
		if wrap && i == n-1 {
			end = minutesPerWeek + windows[0].End
		}
		for m := w.Start; m < w.End; m++ {
			tbl[m] = openMinuteBit | uint32(end-m)
		}
	}

	// Closed gaps: minutes until the next run opens, plus that run's length.
	for i := 0; i < n; i++ {
		gapStart := windows[i].End
		nextOpen := windows[0].Start + minutesPerWeek
		nextRun := windows[0].End - windows[0].Start
		if i+1 < n {
			nextOpen = windows[i+1].Start
			nextRun = windows[i+1].End - windows[i+1].Start
			if wrap && i+1 == n-1 {
				// The last window joins the first across the week boundary.
				nextRun = minutesPerWeek + windows[0].End - windows[i+1].Start
			}
		}
		gapEnd := nextOpen
		if gapEnd > minutesPerWeek {
			gapEnd = minutesPerWeek
		}
		runBits := uint32(nextRun) << 16
		for m := gapStart; m < gapEnd; m++ {
			tbl[m] = runBits | uint32(nextOpen-m)
		}
	}
	// Leading closed minutes before the first window wrap to that window.
	run0 := windows[0].End - windows[0].Start
	runBits := uint32(run0) << 16
	for m := 0; m < windows[0].Start; m++ {
		tbl[m] = runBits | uint32(windows[0].Start-m)
	}
}

// bakeBitmask sets the mask entries for windows. dst must be zeroed beforehand.
func bakeBitmask(dst *bitmask, windows []TimeWindow) {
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
		for m := start; m < end; m++ {
			bm[m] = 1
		}
	}
}

// isPlainJSON reports whether s contains neither a backslash nor a control
// character, i.e. whether it would survive a JSON string round-trip verbatim.
// It is evaluated once per unique parsed expression.
func makeParseSlot(expression string, oh *OpeningHours) *parseSlot {
	ps := &parseSlot{expr: expression, oh: oh}
	if isPlainJSON(expression) {
		ps.json = `"` + expression + `"`
	}
	return ps
}

func isPlainJSON(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' || c == '\\' || c < 0x20 {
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

// windowCount returns the number of disjoint windows in the schedule.
func (oh *OpeningHours) windowCount() int {
	return int(oh.state.Load() & nwinMask)
}

// fillWindows returns the schedule's windows as a slice, expanding inline
// compact windows or a compact single day range into buf when needed. buf
// must have inlineWindowCap entries.
func (oh *OpeningHours) fillWindows(buf *[inlineWindowCap]TimeWindow) []TimeWindow {
	st := oh.state.Load()
	n := int(st & nwinMask)
	if st&compactRangeBit != 0 {
		w := oh.winBuf[0]
		s, e := int(w.start), int(w.end)
		dm := (st >> dayMaskShift) & dayMaskBits
		i := 0
		for ; dm != 0; dm &= dm - 1 {
			base := int(bits.TrailingZeros32(dm)) * 1440
			buf[i] = TimeWindow{Start: base + s, End: base + e}
			i++
		}
		return buf[:i]
	}
	if oh.extra != nil {
		return unsafe.Slice(oh.extra, n)
	}
	for i := 0; i < n; i++ {
		w := oh.winBuf[i]
		buf[i] = TimeWindow{Start: int(w.start), End: int(w.end)}
	}
	return buf[:n]
}

// Windows returns a copy of the disjoint time windows (in week minutes) that comprise the schedule.
func (oh *OpeningHours) Windows() []TimeWindow {
	if oh == nil {
		return nil
	}
	var buf [inlineWindowCap]TimeWindow
	wins := oh.fillWindows(&buf)
	if len(wins) == 0 {
		return nil
	}
	res := make([]TimeWindow, len(wins))
	copy(res, wins)
	return res
}

// hasOpenMinute reports whether the week minute (0..10079) is inside the
// bitmask. The index is invariant-bounded (week minutes are always in range),
// so the raw load avoids the array bounds check on the hottest path.
func hasOpenMinute(bm *bitmask, wm uint) bool {
	return *(*bool)(unsafe.Add(unsafe.Pointer(bm), wm))
}

// IsOpen returns true if the specified time is within opening hours.
//
//go:nosplit
func (oh *OpeningHours) IsOpen(t time.Time) bool {
	// No empty-window guard: an empty schedule has an all-zero bitmask, so the
	// bit test below already returns false.
	if oh == nil {
		return false
	}
	tt := (*timeRepr)(unsafe.Pointer(&t))
	// Package time stores every UTC instant with loc==nil, never &utcLoc,
	// so one pointer test covers UTC.
	if tt.loc == nil && tt.wall&hasMonotonic == 0 {
		// Go's internal epoch (year 1) aligns with the week, so the
		// internal seconds alone carry the weekday: no unix offset or
		// +4320 correction is needed.
		if u := uint64(tt.ext); u < fastWeekLimit {
			if bm := oh.bm.Load(); bm != nil {
				return hasOpenMinute(bm, weekMinuteFast(u))
			}
			return oh.isOpenLazyWeekMinute(weekMinuteFast(u))
		}
	}
	return oh.isOpenSlow(t)
}

// isOpenLazyWeekMinute answers a query for a schedule whose bitmask has not
// been materialized (an uncached parse). Windows are immutable and sorted, so
// scanning them directly is race-free and avoids allocating the 1.2 KB mask
// and 40 KB transition table for one-shot queries. It is kept out of line so
// IsOpen's bitmask hot path pays no call overhead.
//
//go:noinline
func (oh *OpeningHours) isOpenLazyWeekMinute(wm uint) bool {
	st := oh.state.Load()
	n := int(st & nwinMask)
	if n == 0 {
		return false
	}
	if st&compactRangeBit != 0 {
		day := wm / 1440
		if (st>>dayMaskShift)&dayMaskBits&(uint32(1)<<day) == 0 {
			return false
		}
		min := wm - day*1440
		w := oh.winBuf[0]
		return min >= uint(w.start) && min < uint(w.end)
	}
	if oh.extra != nil {
		for _, w := range unsafe.Slice(oh.extra, n) {
			if wm < uint(w.Start) {
				return false
			}
			if wm < uint(w.End) {
				return true
			}
		}
		return false
	}
	for i := range n {
		w := oh.winBuf[i]
		if wm < uint(w.start) {
			return false
		}
		if wm < uint(w.end) {
			return true
		}
	}
	return false
}

// isOpenSlow handles monotonic, pre-year-1 and non-UTC instants so that the
// common path above stays small enough to inline into callers.
//
//go:noinline
func (oh *OpeningHours) isOpenSlow(t time.Time) bool {
	tt := (*timeRepr)(unsafe.Pointer(&t))
	var wm uint
	switch {
	case tt.loc != nil:
		wm = uint(timeToWeekMinuteNonUTC(t))
	case tt.wall&hasMonotonic != 0:
		unixSec := int64(tt.wall<<1>>(nsecShift+1)) + internalToUnix
		if unixSec >= 0 {
			wm = uint((uint64(unixSec)/60 + 4320) % minutesPerWeek)
		} else {
			q := unixSec / 60
			if unixSec%60 != 0 {
				q--
			}
			weekMin := int((q + 4320) % minutesPerWeek)
			if weekMin < 0 {
				weekMin += minutesPerWeek
			}
			wm = uint(weekMin)
		}
	default:
		q := tt.ext / 60
		if tt.ext%60 != 0 && tt.ext < 0 {
			q--
		}
		weekMin := int(q % minutesPerWeek)
		if weekMin < 0 {
			weekMin += minutesPerWeek
		}
		wm = uint(weekMin)
	}
	if bm := oh.bm.Load(); bm != nil {
		return hasOpenMinute(bm, wm)
	}
	return oh.isOpenLazyWeekMinute(wm)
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
	// state is tableNone for both the empty and always-open schedules,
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
	diffMin := int64(e & minuteDeltaMask)
	dur := time.Duration(diffMin)*time.Minute - (time.Duration(sec)*time.Second + time.Duration(nsec))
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
	return &d
}

// TimeToOpen returns the duration until the next opening window starting from `from`,
// and a boolean indicating whether the location ever opens. If currently open, duration is 0.
// This is a zero-allocation value method.
func (oh *OpeningHours) TimeToOpen(from time.Time) (time.Duration, bool) {
	return oh.getTimeToOpen(from)
}

//go:nosplit
func (oh *OpeningHours) getTimeToOpen(from time.Time) (time.Duration, bool) {
	if oh == nil {
		return 0, false
	}
	tbl := oh.trans.Load()
	if tbl == nil {
		return oh.getTimeToOpenSlow(from)
	}
	t, sec, nsec, ok := getWeekMinuteFast(from)
	if !ok {
		return oh.getTimeToOpenSlow(from)
	}
	e := tableLookup(tbl, t)
	if e&openMinuteBit != 0 {
		return 0, true
	}
	return minuteDuration(int64(e&minuteDeltaMask), sec, nsec), true
}

// getTimeToOpenSlow handles lazy tables and non-fast instants. Keeping it out
// of line leaves the common path free of calls, so nothing is spilled there.
//
//go:noinline
func (oh *OpeningHours) getTimeToOpenSlow(from time.Time) (time.Duration, bool) {
	if !oh.ensureTable() {
		if oh.windowCount() == 0 {
			return 0, false
		}
		return 0, true
	}
	t, subMinute := getWeekMinuteSlow(from)
	e := oh.transition(t)
	if e&openMinuteBit != 0 {
		return 0, true
	}
	return time.Duration(e&minuteDeltaMask)*time.Minute - subMinute, true
}

// GetTimeToOpenForDuration returns the wait duration from `from` until an opening window
// that is at least `duration` long begins (or 0 if currently open and remaining continuous slot >= duration).
// Returns nil if no single opening window in the schedule is long enough.
func (oh *OpeningHours) GetTimeToOpenForDuration(from time.Time, duration time.Duration) *time.Duration {
	d, ok := oh.getTimeToOpenForDuration(from, duration)
	if !ok {
		return nil
	}
	return &d
}

// TimeToOpenForDuration returns the wait duration from `from` until an opening window
// of at least `duration` begins, and a boolean indicating if such a window exists.
// This is a zero-allocation value method.
//
//go:nosplit
func (oh *OpeningHours) TimeToOpenForDuration(from time.Time, duration time.Duration) (time.Duration, bool) {
	// Resolve the common case directly instead of paying getWait's frame and
	// four-value return around the table walk, mirroring WhenTime.
	if oh != nil {
		if tbl := oh.trans.Load(); tbl != nil {
			const weekDuration = time.Duration(minutesPerWeek) * time.Minute
			if uint64(duration-1) < uint64(weekDuration) {
				tt := (*timeRepr)(unsafe.Pointer(&from))
				if tt.loc == nil && tt.wall&hasMonotonic == 0 {
					if u := uint64(tt.ext); u < fastWeekLimit {
						hi, lo := bits.Mul64(u*weekReciprocal, minutesPerWeek)
						a := lo >> 58
						t := int(hi)
						sec := int64(a - (a >> 4))
						nsec := int64(tt.wall)
						e := tableLookup(tbl, t)
						if e&openMinuteBit != 0 {
							rem := int(e & minuteDeltaMask)
							subDur := time.Duration(sec)*time.Second + time.Duration(nsec)
							if time.Duration(rem)*time.Minute-subDur >= duration {
								return 0, true
							}
							// The current run is too short; check the run that
							// starts after it closes before walking the table.
							cur := t + rem
							if cur >= minutesPerWeek {
								cur -= minutesPerWeek
							}
							e2 := tableLookup(tbl, cur)
							if time.Duration(e2>>16)*time.Minute >= duration {
								waitMin := rem + int(e2&minuteDeltaMask)
								return time.Duration(int64(waitMin))*time.Minute - subDur, true
							}
						} else if time.Duration(e>>16)*time.Minute >= duration {
							return minuteDuration(int64(e&minuteDeltaMask), sec, nsec), true
						}
						d, _, ok := waitForDuration(tbl, t, sec, nsec, duration)
						return d, ok
					}
				}
			}
		}
	}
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
	tbl := oh.trans.Load()
	if tbl == nil {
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
	d, shiftSec, ok = waitForDuration(tbl, t, sec, nsec, duration)
	return d, shiftSec, true, ok
}

// getWaitSlow handles lazy tables, non-fast instants and out-of-range
// durations.
//
//go:noinline
func (oh *OpeningHours) getWaitSlow(from time.Time, duration time.Duration) (d time.Duration, shiftSec int64, fast bool, ok bool) {
	const weekDuration = time.Duration(minutesPerWeek) * time.Minute
	if !oh.ensureTable() {
		if oh.windowCount() == 0 {
			return 0, 0, false, false
		}
		// Any non-empty schedule without a table is always open: a
		// continuous slot is available even for durations over a week.
		return 0, 0, false, true
	}
	if uint64(duration-1) >= uint64(weekDuration) {
		return 0, 0, false, duration <= 0
	}
	t, subMinute := getWeekMinuteSlow(from)
	sec := int64(subMinute / time.Second)
	nsec := int64(subMinute % time.Second)
	d, shiftSec, ok = waitForDuration(oh.trans.Load(), t, sec, nsec, duration)
	return d, shiftSec, false, ok
}

// waitForDuration walks the transition table until it finds an opening run at
// least `duration` long and returns the wait duration plus the whole-second
// shift to the target minute boundary. It has no calls, so it is a leaf
// function with no stack frame.
func waitForDuration(tbl *transitionTable, t int, sec, nsec int64, duration time.Duration) (d time.Duration, shiftSec int64, ok bool) {
	cur := t
	elapsed := 0
	e := tableLookup(tbl, cur)
	if e&openMinuteBit != 0 {
		rem := int64(e & minuteDeltaMask)
		if time.Duration(rem)*time.Minute-(time.Duration(sec)*time.Second+time.Duration(nsec)) >= duration {
			return 0, 0, true
		}
		cur += int(rem)
		if cur >= minutesPerWeek {
			cur -= minutesPerWeek
		}
		elapsed = int(rem)
	} else {
		// Closed at t: the loaded entry already holds both the delta to the
		// next opening run and that run's length, so resolve it without a
		// second lookup at the same minute.
		startDelta := int(e & minuteDeltaMask)
		runLen := int(e >> 16)
		if time.Duration(runLen)*time.Minute >= duration {
			shiftSec = int64(startDelta)*60 - sec
			return minuteDuration(int64(startDelta), sec, nsec), shiftSec, true
		}
		elapsed = startDelta + runLen
		cur += elapsed
		if cur >= minutesPerWeek {
			cur -= minutesPerWeek
		}
	}

	// Jump from transition to transition through the table until one full week
	// has been traversed. The first long-enough run gives the earliest start.
	// cur is always a closed minute here; one packed load yields both the
	// delta to the next opening run and that run's length.
	for elapsed < minutesPerWeek {
		e := tableLookup(tbl, cur)
		startDelta := int(e & minuteDeltaMask)
		runLen := int(e >> 16)
		start := cur + startDelta
		if start >= minutesPerWeek {
			start -= minutesPerWeek
		}
		if time.Duration(runLen)*time.Minute >= duration {
			waitMin := start - t
			if waitMin <= 0 {
				waitMin += minutesPerWeek
			}
			shiftSec = int64(waitMin)*60 - sec
			return minuteDuration(int64(waitMin), sec, nsec), shiftSec, true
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
func tableLookup(tbl *transitionTable, t int) uint32 {
	return *(*uint32)(unsafe.Add(unsafe.Pointer(tbl), uintptr(t)<<2))
}

// minuteDuration converts a wait of deltaMin whole minutes from a minute
// boundary shifted by sec seconds and nsec nanoseconds into a Duration. The
// common exact-minute instant skips the intermediate seconds conversion.
func minuteDuration(deltaMin, sec, nsec int64) time.Duration {
	if sec|nsec == 0 {
		return time.Duration(deltaMin) * time.Minute
	}
	// Scale the minute delta and the sub-minute remainder independently so
	// the two constant multiplies can issue in parallel (and the remainder
	// no longer sits on the table-load-to-result dependency chain).
	return time.Duration(deltaMin)*time.Minute - (time.Duration(sec)*time.Second + time.Duration(nsec))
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
//
//go:nosplit
func (oh *OpeningHours) WhenTime(from time.Time, duration time.Duration) (time.Time, bool) {
	// Resolve the common case here instead of paying getWait's frame around
	// the table walk, and resolve the first table entry inline so queries
	// answered by it never call into the transition walk.
	if oh != nil {
		if tbl := oh.trans.Load(); tbl != nil {
			const weekDuration = time.Duration(minutesPerWeek) * time.Minute
			if uint64(duration-1) < uint64(weekDuration) {
				ttIn := (*timeRepr)(unsafe.Pointer(&from))
				if ttIn.loc == nil && ttIn.wall&hasMonotonic == 0 && uint64(ttIn.ext) < fastWeekLimit {
					hi, lo := bits.Mul64(uint64(ttIn.ext)*weekReciprocal, minutesPerWeek)
					a := lo >> 58
					t := int(hi)
					sec := int64(a - (a >> 4))
					nsec := int64(ttIn.wall)
					e := tableLookup(tbl, t)
					if e&openMinuteBit != 0 {
						rem := int64(e & minuteDeltaMask)
						if time.Duration(rem)*time.Minute-(time.Duration(sec)*time.Second+time.Duration(nsec)) >= duration {
							return from, true
						}
						// The current run is too short. The next entry after it
						// closes holds the next gap and run length, so resolve a
						// following long-enough run without walking the table.
						cur := t + int(rem)
						if cur >= minutesPerWeek {
							cur -= minutesPerWeek
						}
						e2 := tableLookup(tbl, cur)
						if d2, runLen := int(e2&minuteDeltaMask), int(e2>>16); time.Duration(runLen)*time.Minute >= duration {
							waitMin := int(rem) + d2
							out := timeRepr{ext: ttIn.ext + int64(waitMin)*60 - sec, loc: ttIn.loc}
							return *(*time.Time)(unsafe.Pointer(&out)), true
						}
					} else if time.Duration(e>>16)*time.Minute >= duration {
						startDelta := int64(e & minuteDeltaMask)
						out := timeRepr{ext: ttIn.ext + startDelta*60 - sec, loc: ttIn.loc}
						return *(*time.Time)(unsafe.Pointer(&out)), true
					}
					_, shiftSec, ok := waitForDuration(tbl, t, sec, nsec, duration)
					if !ok {
						return time.Time{}, false
					}
					out := timeRepr{ext: ttIn.ext + shiftSec, loc: ttIn.loc}
					return *(*time.Time)(unsafe.Pointer(&out)), true
				}
			}
		}
	}
	// getWait's fast path is reachable only under the same fast-instant
	// conditions handled above, so any remaining case takes its slow path.
	d, _, _, ok := oh.getWait(from, duration)
	if !ok {
		return time.Time{}, false
	}
	if d == 0 {
		return from, true
	}
	nt, ok := addWholeSeconds(from, d)
	if !ok {
		nt = addDurationSlow(nt, d)
	}
	return nt, true
}

// NextDur returns whether currently open, and the duration until state changes (shift ends or opens).
//
//go:nosplit
func (oh *OpeningHours) NextDur(t time.Time) (bool, time.Duration) {
	if oh == nil {
		return false, 0
	}
	tbl := oh.trans.Load()
	if tbl == nil {
		return oh.nextDurSlow(t)
	}
	min, sec, nsec, ok := getWeekMinuteFast(t)
	if !ok {
		return oh.nextDurSlow(t)
	}
	e := tableLookup(tbl, min)
	return e&openMinuteBit != 0, minuteDuration(int64(e&minuteDeltaMask), sec, nsec)
}

// nextDurSlow handles lazy tables and non-fast instants.
//
//go:noinline
func (oh *OpeningHours) nextDurSlow(t time.Time) (bool, time.Duration) {
	if !oh.ensureTable() {
		if oh.windowCount() == 0 {
			return false, 0
		}
		return true, time.Duration(minutesPerWeek) * time.Minute
	}
	min, subMinute := getWeekMinuteSlow(t)
	e := oh.transition(min)
	dur := time.Duration(e&minuteDeltaMask)*time.Minute - subMinute
	return e&openMinuteBit != 0, dur
}

// NextDate returns whether currently open, and the time when the status changes.
//
//go:nosplit
func (oh *OpeningHours) NextDate(t time.Time) (bool, time.Time) {
	if oh == nil {
		return false, t
	}
	if tbl := oh.trans.Load(); tbl != nil {
		// Common case: a non-monotonic UTC instant at or after year 1. The next
		// state change is always on a minute boundary, so the sub-minute part
		// cancels exactly and the result has nsec == 0; skipping the generic
		// duration addition avoids its division by 1e9 and saturation path.
		raw := t
		tt := (*timeRepr)(unsafe.Pointer(&raw))
		if tt.loc == nil && tt.wall&hasMonotonic == 0 {
			if u := uint64(tt.ext); u < fastWeekLimit {
				hi, lo := bits.Mul64(u*weekReciprocal, minutesPerWeek)
				a := lo >> 58
				sub := int64(a - (a >> 4))
				e := tableLookup(tbl, int(hi))
				rem := int64(e & minuteDeltaMask)
				// The target lies on a minute boundary: ext - sub is the
				// current minute start, so shifting by rem minutes gives
				// ext - sub + rem*60.
				out := timeRepr{ext: tt.ext - sub + (rem << 6) - (rem << 2), loc: tt.loc}
				return e&openMinuteBit != 0, *(*time.Time)(unsafe.Pointer(&out))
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
		dur := time.Duration(e&minuteDeltaMask)*time.Minute - subMinute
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

const (
	openMinuteBit   = uint32(1) << 15
	minuteDeltaMask = uint32(0x7fff)
)

// ensureTable builds the transition table on first use for uncached schedules.
func (oh *OpeningHours) ensureTable() bool {
	w := oh.state.Load()
	if int32(w) < 0 {
		return true
	}
	switch w & stateMask {
	case tableNone:
		return false
	case tableLazy, tableBuilding:
		return oh.ensureLazyTable()
	}
	return false
}

//go:noinline
func (oh *OpeningHours) ensureLazyTable() bool {
	for {
		w := oh.state.Load()
		if int32(w) < 0 {
			return true
		}
		switch w & stateMask {
		case tableNone:
			return false
		case tableLazy:
			if !oh.state.CompareAndSwap(w, (w&^stateMask)|tableBuilding) {
				continue
			}
			nwin := w & nwinMask
			// Preserve the compact single-range descriptor bits so later
			// fillWindows/Windows calls keep reading the right representation.
			compact := w & (compactRangeBit | dayMaskBits<<dayMaskShift)
			var tmp [inlineWindowCap]TimeWindow
			windows := oh.fillWindows(&tmp)
			bm := new(bitmask)
			bakeBitmask(bm, windows)
			oh.bm.Store(bm)
			built := needsTransitionTable(windows)
			if built {
				tbl := new(transitionTable)
				buildTransitionTable(tbl, windows)
				oh.trans.Store(tbl)
				oh.state.Store(tableReadyBit | compact | nwin)
			} else {
				oh.state.Store(compact | nwin)
			}
			return built
		default: // tableBuilding: another goroutine is publishing the table.
			runtime.Gosched()
		}
	}
}

// transition returns the precomputed table entry for week minute t.
func (oh *OpeningHours) transition(t int) uint32 {
	return tableLookup(oh.trans.Load(), t)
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
	oh.extra = p.extra
	oh.winBuf = p.winBuf
	oh.bm.Store(p.bm.Load())
	oh.trans.Store(p.trans.Load())
	oh.state.Store(p.state.Load())
	return nil
}

// DecodeJSON parses a JSON string of an opening_hours expression and returns the
// corresponding *OpeningHours (a shared, interned instance — not a copy). It is a
// dependency-free, reflection-free decode entry point: the common plain-string
// case resolves through the lock-free L1 cache with zero allocations, and escaped
// JSON strings are handled by a small hand-rolled scanner instead of
// encoding/json.
func DecodeJSON(data []byte) (*OpeningHours, error) {
	// A cached plain expression stores its canonical quoted JSON form, so
	// matching that string against the raw input validates length, both quote
	// bytes and every content byte in a single comparison, without first
	// scanning for escapes or stripping quotes. Anything else falls through
	// to the general decoder.
	slot := (*parseSlot)(atomic.LoadPointer(&l1Cache))
	n := len(slot.json)
	if len(data) == n && n != 0 {
		sp := unsafe.Pointer(unsafe.StringData(slot.json))
		bp := unsafe.Pointer(unsafe.SliceData(data))
		var equal bool
		switch {
		case n >= 32 && n < 64:
			// Compare the first 32 bytes and overlapping 8-byte windows from
			// the end without a loop or memequal call.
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
		case n >= 8:
			i := 0
			equal = true
			for ; i+8 <= n; i += 8 {
				if *(*uint64)(unsafe.Add(sp, i)) != *(*uint64)(unsafe.Add(bp, i)) {
					equal = false
					break
				}
			}
			if equal && i < n {
				off := n - 8
				equal = *(*uint64)(unsafe.Add(sp, off)) == *(*uint64)(unsafe.Add(bp, off))
			}
		default:
			equal = true
			for i := 0; i < n; i++ {
				if *(*byte)(unsafe.Add(sp, i)) != *(*byte)(unsafe.Add(bp, i)) {
					equal = false
					break
				}
			}
		}
		if equal {
			return slot.oh, nil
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
			if i != n-1 {
				return "", errNotJSONString
			}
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
const (
	// fastWeekLimit bounds the internal seconds handled by the reciprocal
	// reduction below. It keeps the rounding error of the 64-bit multiply
	// well below one minute/second unit; it covers ~34,800 years after year 1.
	fastWeekLimit  = uint64(1) << 40
	weekReciprocal = 30500568904944 // ceil(2^64 / 604800)
)

// weekMinuteFast reduces non-negative internal seconds u (< fastWeekLimit) to
// the week minute. It multiplies by ceil(2^64/604800) and takes the high half
// of a second multiply by 10080, so only one constant multiply is needed at
// the call site instead of a division by 60 and one by 604800.
func weekMinuteFast(u uint64) uint {
	hi, _ := bits.Mul64(u*weekReciprocal, minutesPerWeek)
	return uint(hi)
}

func getWeekMinuteFast(dt time.Time) (min int, sec int64, nsec int64, ok bool) {
	tt := (*timeRepr)(unsafe.Pointer(&dt))
	if tt.loc == nil && tt.wall&hasMonotonic == 0 {
		if u := uint64(tt.ext); u < fastWeekLimit {
			hi, lo := bits.Mul64(u*weekReciprocal, minutesPerWeek)
			a := lo >> 58
			return int(hi), int64(a - (a >> 4)), int64(tt.wall), true
		}
	}
	return 0, 0, 0, false
}

// getWeekMinuteSlow handles monotonic, pre-year-1 and non-UTC instants.
func getWeekMinuteSlow(dt time.Time) (int, time.Duration) {
	tt := (*timeRepr)(unsafe.Pointer(&dt))
	if tt.loc == nil && tt.wall&hasMonotonic == 0 {
		// Non-monotonic UTC reaches here only when ext < 0 (pre-year-1).
		return getWeekMinuteNegative(tt.ext, int64(tt.wall))
	}
	if tt.loc != nil {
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
	if ext%60 != 0 && ext < 0 {
		q--
	}
	weekMin := int(q % minutesPerWeek)
	if weekMin < 0 {
		weekMin += minutesPerWeek
	}
	return weekMin, time.Duration(ext-q*60)*time.Second + time.Duration(nsec)
}

func getWeekMinuteNegativeUnix(unixSec, nsec int64) (int, time.Duration) {
	q := unixSec / 60
	if unixSec%60 != 0 && unixSec < 0 {
		q--
	}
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

// Packed layout of OpeningHours.state: low 16 bits hold the window count;
// bits 29..30 hold the non-ready lifecycle state; bit 31 marks a published
// transition table.
const (
	nwinMask        = uint32(0xffff)
	dayMaskShift    = 16
	dayMaskBits     = uint32(0x7f)
	compactRangeBit = uint32(1) << 28
	stateMask       = uint32(3) << 29
	tableNone       = uint32(0)
	tableLazy       = uint32(1) << 29
	tableBuilding   = uint32(2) << 29
	tableReadyBit   = uint32(1) << 31
)

// timeRange packs a start minute (bits 0..10), an end minute (bits 11..21)
// and the 0/1 day offset (bit 22). Week minutes stay below 1441, so the
// packed form keeps openingRule at four words and cheap to return by value.
type timeRange uint32

const (
	trStartMask = 0x7ff
	trEndShift  = 11
	trDayShift  = 22
)

func makeTimeRange(start, end, dayOffset int) timeRange {
	return timeRange(uint32(start) | uint32(end)<<trEndShift | uint32(dayOffset)<<trDayShift)
}

func (tr timeRange) start() int     { return int(tr & trStartMask) }
func (tr timeRange) end() int       { return int((tr >> trEndShift) & trStartMask) }
func (tr timeRange) dayOffset() int { return int((tr >> trDayShift) & 1) }

// ruleExtraRanges holds the rare ranges beyond the four stored inline.
type ruleExtraRanges struct {
	ranges []timeRange
}

type openingRule struct {
	extra      *ruleExtraRanges
	TimeRanges [4]timeRange
	DayMask    uint8
	IsOff      bool
	IsAllDay   bool
	NumRanges  uint8
}

func (r *openingRule) addRange(tr timeRange) {
	if r.NumRanges < 4 {
		r.TimeRanges[r.NumRanges] = tr
		r.NumRanges++
		return
	}
	if r.extra == nil {
		r.extra = &ruleExtraRanges{}
	}
	r.extra.ranges = append(r.extra.ranges, tr)
}

func (r *openingRule) hasRanges() bool {
	return r.NumRanges > 0 || r.extra != nil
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

	if ruleString == "24/7" {
		rule.DayMask = 0x7F
		rule.IsAllDay = true
		return rule
	}
	// Every off/closed/open spelling ends in one of these letters, so a
	// time-range rule ending in a digit (the common case) skips all suffix
	// probes at the cost of a single final-byte check.
	if n := len(ruleString); n > 0 {
		switch ruleString[n-1] {
		case 'f', 'F', 'd', 'D', 'n', 'N':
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
			} else if equalFoldASCII(ruleString, "open") {
				rule.DayMask = 0x7F
				rule.IsAllDay = true
				return rule
			}
		}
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

// dayRangeMasks[start][end] is the inclusive cyclic weekday mask from start
// to end (day indices 0..6), precomputed to avoid a per-bit loop.
var dayRangeMasks = [7][7]uint8{
	{0x01, 0x03, 0x07, 0x0f, 0x1f, 0x3f, 0x7f},
	{0x7f, 0x02, 0x06, 0x0e, 0x1e, 0x3e, 0x7e},
	{0x7d, 0x7f, 0x04, 0x0c, 0x1c, 0x3c, 0x7c},
	{0x79, 0x7b, 0x7f, 0x08, 0x18, 0x38, 0x78},
	{0x71, 0x73, 0x77, 0x7f, 0x10, 0x30, 0x70},
	{0x61, 0x63, 0x67, 0x6f, 0x7f, 0x20, 0x60},
	{0x41, 0x43, 0x47, 0x4f, 0x5f, 0x7f, 0x40},
}

// dayPairTable maps a lowercase two-letter weekday pair, indexed by
// (first-'a')*26 + (second-'a'), to day index+1; zero marks an invalid pair.
var dayPairTable = func() (t [26 * 26]int8) {
	t[('m'-'a')*26+('o'-'a')] = 1
	t[('t'-'a')*26+('u'-'a')] = 2
	t[('w'-'a')*26+('e'-'a')] = 3
	t[('t'-'a')*26+('h'-'a')] = 4
	t[('f'-'a')*26+('r'-'a')] = 5
	t[('s'-'a')*26+('a'-'a')] = 6
	t[('s'-'a')*26+('u'-'a')] = 7
	return t
}()

// dayTwo maps a two-letter weekday abbreviation (any case) to its index,
// or -1. It is the branch-light core of parseDayMask's fast paths.
func dayTwo(s string) int {
	x0 := (s[0] | 0x20) - 'a'
	x1 := (s[1] | 0x20) - 'a'
	if x0 > 25 || x1 > 25 {
		return -1
	}
	return int(dayPairTable[int(x0)*26+int(x1)]) - 1
}

func parseDayMask(dayPart string) int {
	// Fast paths for the two most common day forms: a single two-letter day
	// and a two-letter range. Anything else falls through to the general parser.
	switch len(dayPart) {
	case 2:
		if d := dayTwo(dayPart); d >= 0 {
			return 1 << d
		}
		return 0
	case 5:
		if dayPart[2] == '-' {
			start := dayTwo(dayPart[:2])
			end := dayTwo(dayPart[3:])
			if start < 0 || end < 0 {
				return 0
			}
			return int(dayRangeMasks[start][end])
		}
	}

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
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	j := len(s)
	for j > i && (s[j-1] == ' ' || s[j-1] == '\t') {
		j--
	}
	return s[i:j]
}

// trimSpaceUnicodeFast returns strings.TrimSpace(s). Most expression strings
// start and end with a printable ASCII byte, in which case no Unicode
// whitespace can be trimmed from either end and s is returned directly.
func trimSpaceUnicodeFast(s string) string {
	if len(s) == 0 {
		return s
	}
	if c := s[0]; c > ' ' && c < 0x7f {
		if c := s[len(s)-1]; c > ' ' && c < 0x7f {
			return s
		}
	}
	return strings.TrimSpace(s)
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
	// Fast path for a single standard "HH:MM-HH:MM" range, the most common
	// form, avoiding the loop, comma/dash scans and two helper calls.
	if len(timePart) == 11 && timePart[5] == '-' {
		s, ok1 := parseTime5(timePart[:5])
		e, ok2 := parseTime5(timePart[6:])
		if ok1 && ok2 {
			switch {
			case s == 0 && e == 0:
				rule.addRange(makeTimeRange(0, 1440, 0))
			case s < e:
				rule.addRange(makeTimeRange(s, e, 0))
			case s > e:
				rule.addRange(makeTimeRange(s, 1440, 0))
				rule.addRange(makeTimeRange(0, e, 1))
			}
			return
		}
	}
	// timePart arrives already trimmed by parseOpeningRule, so a single
	// comma-free group needs no second trim pass.
	remaining := timePart
	needsTrim := false
	for len(remaining) > 0 {
		var group string
		if idx := strings.IndexByte(remaining, ','); idx >= 0 {
			group = remaining[:idx]
			remaining = remaining[idx+1:]
			needsTrim = true
		} else {
			group = remaining
			remaining = ""
		}
		if needsTrim {
			group = trimSpaceFast(group)
		}
		if group == "" {
			continue
		}
		if group == "24/7" || group == "00:00-24:00" || group == "00:00-00:00" {
			rule.addRange(makeTimeRange(0, 1440, 0))
		} else if dashIdx := strings.IndexByte(group, '-'); dashIdx >= 0 {
			part1 := group[:dashIdx]
			part2 := group[dashIdx+1:]
			s, ok1 := tryParseTimeMin(part1)
			e, ok2 := tryParseTimeMin(part2)
			if ok1 && ok2 {
				if s == 0 && e == 0 {
					rule.addRange(makeTimeRange(0, 1440, 0))
				} else if s < e {
					rule.addRange(makeTimeRange(s, e, 0))
				} else if s > e {
					rule.addRange(makeTimeRange(s, 1440, 0))
					rule.addRange(makeTimeRange(0, e, 1))
				}
			}
		} else if strings.HasSuffix(group, "+") {
			sOnly, ok := tryParseTimeMin(group[:len(group)-1])
			if ok {
				rule.addRange(makeTimeRange(sOnly, 1440, 0))
			}
		}
	}
}

func parseTime5(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	h0, h1, m0, m1 := s[0]-'0', s[1]-'0', s[3]-'0', s[4]-'0'
	if h0 < 10 && h1 < 10 && m0 < 10 && m1 < 10 {
		h := int(h0)*10 + int(h1)
		m := int(m0)*10 + int(m1)
		if h < 24 && m < 60 {
			return h*60 + m, true
		}
	}
	return 0, false
}

func tryParseTimeMin(s string) (int, bool) {
	// Fast path for standard "HH:MM" / "H:MM" with no surrounding whitespace.
	if n := len(s); n == 5 && s[2] == ':' {
		if v, ok := parseTime5(s); ok {
			return v, true
		}
	} else if n == 4 && s[1] == ':' {
		h0, m0, m1 := s[0]-'0', s[2]-'0', s[3]-'0'
		if h0 < 10 && m0 < 10 && m1 < 10 {
			m := int(m0*10 + m1)
			if m < 60 {
				return int(h0)*60 + m, true
			}
		}
	}
	s = trimSpaceFast(s)
	if s == "24:00" {
		return 1440, true
	}
	n := len(s)
	// Fast path for standard "HH:MM" (5 bytes)
	if n == 5 && s[2] == ':' {
		if v, ok := parseTime5(s); ok {
			return v, true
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

// appendRuleWindows appends one parsed rule's expanded week windows to dst in
// generation order and reports whether those generated windows are already in
// non-decreasing Start order (the accumulator itself is kept sorted).
func appendRuleWindows(dst []TimeWindow, rule *openingRule) ([]TimeWindow, bool) {
	first := len(dst)
	sorted := true
	add := func(w TimeWindow) {
		if len(dst) > first && w.Start < dst[len(dst)-1].Start {
			sorted = false
		}
		dst = append(dst, w)
	}
	for dayMask := rule.DayMask; dayMask != 0; dayMask &= dayMask - 1 {
		day := bits.TrailingZeros8(dayMask)
		if rule.IsAllDay {
			dayOffset := day * 1440
			add(TimeWindow{Start: dayOffset, End: dayOffset + 1440})
		} else {
			for k := 0; k < int(rule.NumRanges); k++ {
				tr := rule.TimeRanges[k]
				targetDay := day + tr.dayOffset()
				if uint(targetDay) >= 7 {
					targetDay %= 7
				}
				dayOffset := targetDay * 1440
				add(TimeWindow{
					Start: dayOffset + tr.start(),
					End:   dayOffset + tr.end(),
				})
			}
			if rule.extra != nil {
				for _, tr := range rule.extra.ranges {
					targetDay := day + tr.dayOffset()
					if uint(targetDay) >= 7 {
						targetDay %= 7
					}
					dayOffset := targetDay * 1440
					add(TimeWindow{
						Start: dayOffset + tr.start(),
						End:   dayOffset + tr.end(),
					})
				}
			}
		}
	}
	return dst, sorted
}

// applyRule expands one parsed rule into week-minute windows and applies it to
// the accumulated openIntervals (appending and merging, or subtracting for off
// rules). The returned slice is sorted and disjoint.
func applyRule(openIntervals []TimeWindow, rule *openingRule) []TimeWindow {
	if rule.IsOff {
		var ruleBuf [16]TimeWindow
		ruleWindows, _ := appendRuleWindows(ruleBuf[:0], rule)
		return subtractWindowsInPlace(openIntervals, ruleWindows)
	}
	startLen := len(openIntervals)
	// Fast path: one range per day that neither wraps into the next day nor
	// spans a whole day. Its per-day windows are generated in ascending,
	// non-overlapping order with a gap between days, so no sort or merge is
	// needed (only a concatenation merge when earlier rules are present).
	if rule.NumRanges == 1 && rule.extra == nil {
		tr := rule.TimeRanges[0]
		s, e := tr.start(), tr.end()
		if tr.dayOffset() == 0 && s < e && !(s == 0 && e == 1440) {
			for dm := rule.DayMask; dm != 0; dm &= dm - 1 {
				day := bits.TrailingZeros8(dm)
				base := day * 1440
				openIntervals = append(openIntervals, TimeWindow{Start: base + s, End: base + e})
			}
			if len(openIntervals) == startLen {
				return openIntervals
			}
			if startLen == 0 {
				return openIntervals
			}
			if openIntervals[startLen-1].Start <= openIntervals[startLen].Start {
				return mergeSortedWindowsInPlace(openIntervals)
			}
			return mergeWindowsInPlace(openIntervals)
		}
	}
	var sorted bool
	openIntervals, sorted = appendRuleWindows(openIntervals, rule)
	if len(openIntervals) == startLen {
		return openIntervals
	}
	// openIntervals was sorted; when the new windows are sorted and do not
	// precede the old ones, the concatenation is already sorted and merge can
	// skip the sort pass.
	if sorted && (startLen == 0 || openIntervals[startLen-1].Start <= openIntervals[startLen].Start) {
		return mergeSortedWindowsInPlace(openIntervals)
	}
	return mergeWindowsInPlace(openIntervals)
}

// bakeRules expands a list of parsed rules into the final window slice.
func bakeRules(rules []openingRule) []TimeWindow {
	var openBuf [32]TimeWindow
	openIntervals := openBuf[:0]
	for i := range rules {
		openIntervals = applyRule(openIntervals, &rules[i])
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
