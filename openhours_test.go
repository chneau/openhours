package openhours

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

// ====================================================================
// Tests for OpeningHours API
// ====================================================================

func TestIsOpen(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		dateTime   time.Time
		expected   bool
	}{
		// Basic daily range
		{"Mo-Fr Monday 10am", "Mo-Fr 08:00-17:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), true},
		{"Mo-Fr Monday 7:59am", "Mo-Fr 08:00-17:00", time.Date(2026, 5, 18, 7, 59, 0, 0, time.UTC), false},
		{"Mo-Fr Monday 5pm", "Mo-Fr 08:00-17:00", time.Date(2026, 5, 18, 17, 0, 0, 0, time.UTC), false},
		{"Mo-Fr Saturday 10am", "Mo-Fr 08:00-17:00", time.Date(2026, 5, 23, 10, 0, 0, 0, time.UTC), false},

		// Multiple time intervals
		{"Mo-Fr lunch break 12:30pm", "Mo-Fr 08:00-12:00, 13:00-17:00", time.Date(2026, 5, 18, 12, 30, 0, 0, time.UTC), false},
		{"Mo-Fr afternoon 2pm", "Mo-Fr 08:00-12:00, 13:00-17:00", time.Date(2026, 5, 18, 14, 0, 0, 0, time.UTC), true},

		// Multiple rules
		{"Multiple rules Sa 10am", "Mo-Fr 08:00-17:00; Sa 08:00-12:00", time.Date(2026, 5, 23, 10, 0, 0, 0, time.UTC), true},
		{"Multiple rules Sa 2pm", "Mo-Fr 08:00-17:00; Sa 08:00-12:00", time.Date(2026, 5, 23, 14, 0, 0, 0, time.UTC), false},

		// Off modifier (override)
		{"Off modifier Tu 12:30pm", "Mo-Su 00:00-24:00; Tu 12:00-13:00 off", time.Date(2026, 5, 19, 12, 30, 0, 0, time.UTC), false},
		{"Off modifier Tu 2pm", "Mo-Su 00:00-24:00; Tu 12:00-13:00 off", time.Date(2026, 5, 19, 14, 0, 0, 0, time.UTC), true},
		{"Closed modifier Tu 12:30pm", "Mo-Su 00:00-24:00; Tu 12:00-13:00 closed", time.Date(2026, 5, 19, 12, 30, 0, 0, time.UTC), false},

		// 24/7 shortcut
		{"24/7 Sunday night", "24/7", time.Date(2026, 5, 24, 23, 59, 59, 0, time.UTC), true},

		// Wrap around day range
		{"Wrap around day range Sa-Su Sunday 10am", "Sa-Su 08:00-12:00", time.Date(2026, 5, 24, 10, 0, 0, 0, time.UTC), true},
		{"Wrap around day range Sa-Su Monday 10am", "Sa-Su 08:00-12:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},

		// Open ended
		{"Open ended Mo 10:00+ at 10pm", "Mo 10:00+", time.Date(2026, 5, 18, 22, 0, 0, 0, time.UTC), true},

		// No days (assume every day)
		{"No days 10:00-12:00 Mon 11am", "10:00-12:00", time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), true},
		{"No days 10:00-12:00 Sat 11am", "10:00-12:00", time.Date(2026, 5, 23, 11, 0, 0, 0, time.UTC), true},

		// 00:00-24:00 (Every day, all day)
		{"00:00-24:00 Mon midnight", "00:00-24:00", time.Date(2026, 5, 18, 0, 0, 0, 0, time.UTC), true},
		{"00:00-24:00 Mon noon", "00:00-24:00", time.Date(2026, 5, 18, 12, 0, 0, 0, time.UTC), true},
		{"00:00-24:00 Sun night", "00:00-24:00", time.Date(2026, 5, 24, 23, 59, 0, 0, time.UTC), true},

		// Invalid Syntax & Fallback Tests
		{"Invalid 'invalid'", "invalid", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},
		{"Invalid 'Mo invalid'", "Mo invalid", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},
		{"Invalid 'Mo 25:00-26:00'", "Mo 25:00-26:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},
		{"Invalid 'Xx 08:00-17:00'", "Xx 08:00-17:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},
		{"Empty ''", "", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},
		{"Spaces '   '", "   ", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), false},

		// Valid day selector without time range defaults to 24h on those days
		{"Mo all day midnight", "Mo", time.Date(2026, 5, 18, 0, 0, 0, 0, time.UTC), true},
		{"Mo all day noon", "Mo", time.Date(2026, 5, 18, 12, 0, 0, 0, time.UTC), true},
		{"Mo all day 23:59", "Mo", time.Date(2026, 5, 18, 23, 59, 0, 0, time.UTC), true},
		{"Mo all day Tue 10am", "Mo", time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC), false},
		{"Mo-Fr Mon 10am", "Mo-Fr", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), true},
		{"Mo-Fr Sat 10am", "Mo-Fr", time.Date(2026, 5, 23, 10, 0, 0, 0, time.UTC), false},

		// Overnight Shift Tests
		// Mid-week overnight shift: Monday 22:00 to Tuesday 04:00
		{"Mo 22:00-04:00 Mon 21:59", "Mo 22:00-04:00", time.Date(2026, 5, 18, 21, 59, 0, 0, time.UTC), false},
		{"Mo 22:00-04:00 Mon 22:00", "Mo 22:00-04:00", time.Date(2026, 5, 18, 22, 0, 0, 0, time.UTC), true},
		{"Mo 22:00-04:00 Mon 23:30", "Mo 22:00-04:00", time.Date(2026, 5, 18, 23, 30, 0, 0, time.UTC), true},
		{"Mo 22:00-04:00 Tue 00:30", "Mo 22:00-04:00", time.Date(2026, 5, 19, 0, 30, 0, 0, time.UTC), true},
		{"Mo 22:00-04:00 Tue 03:59", "Mo 22:00-04:00", time.Date(2026, 5, 19, 3, 59, 0, 0, time.UTC), true},
		{"Mo 22:00-04:00 Tue 04:00", "Mo 22:00-04:00", time.Date(2026, 5, 19, 4, 0, 0, 0, time.UTC), false},

		// Week wrap-around overnight shift: Sunday 22:00 to Monday 04:00
		{"Su 22:00-04:00 Sun 21:59", "Su 22:00-04:00", time.Date(2026, 5, 24, 21, 59, 0, 0, time.UTC), false},
		{"Su 22:00-04:00 Sun 22:00", "Su 22:00-04:00", time.Date(2026, 5, 24, 22, 0, 0, 0, time.UTC), true},
		{"Su 22:00-04:00 Sun 23:59", "Su 22:00-04:00", time.Date(2026, 5, 24, 23, 59, 0, 0, time.UTC), true},
		{"Su 22:00-04:00 Mon 00:01", "Su 22:00-04:00", time.Date(2026, 5, 18, 0, 1, 0, 0, time.UTC), true},
		{"Su 22:00-04:00 Mon 03:59", "Su 22:00-04:00", time.Date(2026, 5, 18, 3, 59, 0, 0, time.UTC), true},
		{"Su 22:00-04:00 Mon 04:00", "Su 22:00-04:00", time.Date(2026, 5, 18, 4, 0, 0, 0, time.UTC), false},

		// Multi-day overnight shift
		{"Mo-Fr 22:00-04:00 Mon 23:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 18, 23, 0, 0, 0, time.UTC), true},
		{"Mo-Fr 22:00-04:00 Tue 02:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 19, 2, 0, 0, 0, time.UTC), true},
		{"Mo-Fr 22:00-04:00 Fri 23:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 22, 23, 0, 0, 0, time.UTC), true},
		{"Mo-Fr 22:00-04:00 Sat 02:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 23, 2, 0, 0, 0, time.UTC), true},
		{"Mo-Fr 22:00-04:00 Sat 23:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 23, 23, 0, 0, 0, time.UTC), false},
		{"Mo-Fr 22:00-04:00 Sun 02:00", "Mo-Fr 22:00-04:00", time.Date(2026, 5, 24, 2, 0, 0, 0, time.UTC), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oh := Parse(tt.expression)
			got := oh.IsOpen(tt.dateTime)
			if got != tt.expected {
				t.Errorf("Parse(%q).IsOpen(%v) = %v, want %v", tt.expression, tt.dateTime, got, tt.expected)
			}
			if oh.Match(tt.dateTime) != tt.expected {
				t.Errorf("Parse(%q).Match(%v) = %v, want %v", tt.expression, tt.dateTime, oh.Match(tt.dateTime), tt.expected)
			}
		})
	}
}

func TestGetCurrentShiftEnd(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		dateTime   time.Time
		expected   *time.Time
	}{
		{
			"Mo-Fr 08:00-17:00 at 10am",
			"Mo-Fr 08:00-17:00",
			time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC),
			timePtr(time.Date(2026, 5, 18, 17, 0, 0, 0, time.UTC)),
		},
		{
			"Mo-Fr 08:00-17:00 at 17:30",
			"Mo-Fr 08:00-17:00",
			time.Date(2026, 5, 18, 17, 30, 0, 0, time.UTC),
			nil,
		},
		{
			"Mo 22:00-04:00 at Mon 23:00",
			"Mo 22:00-04:00",
			time.Date(2026, 5, 18, 23, 0, 0, 0, time.UTC),
			timePtr(time.Date(2026, 5, 19, 4, 0, 0, 0, time.UTC)),
		},
		{
			"Mo 22:00-04:00 at Tue 02:00",
			"Mo 22:00-04:00",
			time.Date(2026, 5, 19, 2, 0, 0, 0, time.UTC),
			timePtr(time.Date(2026, 5, 19, 4, 0, 0, 0, time.UTC)),
		},
		{
			"Su 22:00-04:00 at Sun 23:00",
			"Su 22:00-04:00",
			time.Date(2026, 5, 24, 23, 0, 0, 0, time.UTC),
			timePtr(time.Date(2026, 5, 25, 4, 0, 0, 0, time.UTC)),
		},
		{
			"Su 22:00-04:00 at Mon 02:00",
			"Su 22:00-04:00",
			time.Date(2026, 5, 18, 2, 0, 0, 0, time.UTC),
			timePtr(time.Date(2026, 5, 18, 4, 0, 0, 0, time.UTC)),
		},
		{
			"24/7 at 10am -> null",
			"24/7",
			time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC),
			nil,
		},
		{
			"empty at 10am -> null",
			"",
			time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC),
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oh := Parse(tt.expression)
			got := oh.GetCurrentShiftEnd(tt.dateTime)
			if (got == nil && tt.expected != nil) || (got != nil && tt.expected == nil) {
				t.Errorf("Parse(%q).GetCurrentShiftEnd(%v) = %v, want %v", tt.expression, tt.dateTime, got, tt.expected)
			} else if got != nil && tt.expected != nil && !got.Equal(*tt.expected) {
				t.Errorf("Parse(%q).GetCurrentShiftEnd(%v) = %v, want %v", tt.expression, tt.dateTime, *got, *tt.expected)
			}
		})
	}
}

func TestGetTimeToOpen(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		dateTime   time.Time
		expected   *time.Duration
	}{
		// Monday 8am to next Monday 8am (6 day wait)
		{"Mo 08:00-16:00 from Tue 8am", "Mo 08:00-16:00", time.Date(2026, 5, 19, 8, 0, 0, 0, time.UTC), durPtr(6 * 24 * time.Hour)},

		// Already open
		{"10:00-12:00 from Mon 11am", "10:00-12:00", time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), durPtr(0)},

		// Opens later today
		{"10:00-12:00 from Mon 9am", "10:00-12:00", time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC), durPtr(time.Hour)},

		// Opens tomorrow
		{"Mo 10:00-12:00 from Sun 10am", "Mo 10:00-12:00", time.Date(2026, 5, 17, 10, 0, 0, 0, time.UTC), durPtr(24 * time.Hour)},

		// Multiple ranges
		{"08:00-10:00, 14:00-16:00 from 11am", "08:00-10:00, 14:00-16:00", time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), durPtr(3 * time.Hour)},

		// Null case: Never opens
		{"empty string", "", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oh := Parse(tt.expression)
			got := oh.GetTimeToOpen(tt.dateTime)
			if (got == nil && tt.expected != nil) || (got != nil && tt.expected == nil) {
				t.Errorf("Parse(%q).GetTimeToOpen(%v) = %v, want %v", tt.expression, tt.dateTime, got, tt.expected)
			} else if got != nil && tt.expected != nil && *got != *tt.expected {
				t.Errorf("Parse(%q).GetTimeToOpen(%v) = %v, want %v", tt.expression, tt.dateTime, *got, *tt.expected)
			}
		})
	}
}

func TestZeroWaitResultsAreIndependent(t *testing.T) {
	now := time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC)
	always := Parse("24/7")
	weekdays := Parse("Mo-Fr 09:00-17:00")
	wait := always.GetTimeToOpen(now)
	slot := weekdays.GetTimeToOpenForDuration(now, time.Hour)
	if wait == nil || slot == nil || *wait != 0 || *slot != 0 {
		t.Fatal("both schedules should be open immediately")
	}

	*wait += time.Minute
	if *slot != 0 {
		t.Errorf("adjusting one wait changed another schedule's wait to %v", *slot)
	}
	*slot += time.Hour
	if got := always.GetTimeToOpen(now); got == nil || *got != 0 {
		t.Error("GetTimeToOpen reused a modified result")
	}
	if got := weekdays.GetTimeToOpenForDuration(now, time.Hour); got == nil || *got != 0 {
		t.Error("GetTimeToOpenForDuration reused a modified result")
	}
}

func TestGetTimeToOpenForDuration(t *testing.T) {
	lunchBreakExpr := "Mo-Fr 08:00-12:00, 13:00-17:00"
	weekendExpr := "Mo-Fr 08:00-17:00; Sa 08:00-12:00"
	exclusionExpr := "Mo-Su 00:00-24:00; Tu 12:00-13:00 off"

	tests := []struct {
		name       string
		expression string
		dateTime   time.Time
		duration   time.Duration
		expected   *time.Duration
	}{
		// Monday 8am, opens 10-12, ask for 1h -> Wait 2h (until 10am)
		{"10:00-12:00 from 8am for 1h", "10:00-12:00", time.Date(2026, 5, 18, 8, 0, 0, 0, time.UTC), time.Hour, durPtr(2 * time.Hour)},

		// Monday 11am, opens 10-12, ask for 2h -> Current window too short (only 1h left), Wait 23h (until Tuesday 10am)
		{"10:00-12:00 from 11am for 2h", "10:00-12:00", time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), 2 * time.Hour, durPtr(23 * time.Hour)},

		// Already open and fits
		{"10:00-14:00 from 11am for 2h", "10:00-14:00", time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), 2 * time.Hour, durPtr(0)},

		// Multiple slots, first too short: 7am to 2pm
		{"08:00-09:00, 14:00-17:00 from 7am for 2h", "08:00-09:00, 14:00-17:00", time.Date(2026, 5, 18, 7, 0, 0, 0, time.UTC), 2 * time.Hour, durPtr(7 * time.Hour)},

		// Wrap-around loop optimization fix test case:
		// Tu 08-09 (1h), We 08-10 (2h), Th 08-20 (12h). Query at Tue 10:00 for 10h duration.
		// Needs to skip Tu 08-09 (passed) and We 08-10 (too short) and find Th 08-20.
		{"Tu 08-09; We 08-10; Th 08-20 from Tue 10am for 10h", "Tu 08:00-09:00; We 08:00-10:00; Th 08:00-20:00", time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC), 10 * time.Hour, durPtr(46 * time.Hour)},

		// Overnight shift duration test
		{"Su 22:00-04:00 from Sun 9pm for 5h", "Su 22:00-04:00", time.Date(2026, 5, 24, 21, 0, 0, 0, time.UTC), 5 * time.Hour, durPtr(time.Hour)},

		// Complex Case: Lunch Breaks
		// Ask for 2h at 10am (Fits in morning)
		{"Lunch breaks 10am for 2h", lunchBreakExpr, time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), 2 * time.Hour, durPtr(0)},
		// Ask for 3h at 11am (Does NOT fit in morning, must wait until 1pm)
		{"Lunch breaks 11am for 3h", lunchBreakExpr, time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC), 3 * time.Hour, durPtr(2 * time.Hour)},
		// Ask for 5h (Never fits in any single slot)
		{"Lunch breaks 9am for 5h", lunchBreakExpr, time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC), 5 * time.Hour, nil},

		// Complex Case: Weekend Overrides
		// Friday 4pm, ask for 4h (Only 1h left today, tomorrow only 4h) -> Wait until Sat 8am (wait 16h)
		{"Weekend overrides Fri 4pm for 4h", weekendExpr, time.Date(2026, 5, 22, 16, 0, 0, 0, time.UTC), 4 * time.Hour, durPtr(16 * time.Hour)},
		// Friday 4pm, ask for 6h (Doesn't fit Sat, wait until Mon 8am) -> Wait 64h
		{"Weekend overrides Fri 4pm for 6h", weekendExpr, time.Date(2026, 5, 22, 16, 0, 0, 0, time.UTC), 6 * time.Hour, durPtr(64 * time.Hour)},

		// Complex Case: Exclusions
		// Tuesday 11:30am, ask for 1h (Only 30m left before 'off') -> Wait until 1pm (Wait 1.5h)
		{"Exclusions Tue 11:30am for 1h", exclusionExpr, time.Date(2026, 5, 19, 11, 30, 0, 0, time.UTC), time.Hour, durPtr(90 * time.Minute)},
		// Tuesday 11:30am, ask for 24h -> Next 24h continuous slot starts Tue 13:00 (Wait 1.5h)
		{"Exclusions Tue 11:30am for 24h", exclusionExpr, time.Date(2026, 5, 19, 11, 30, 0, 0, time.UTC), 24 * time.Hour, durPtr(90 * time.Minute)},

		// Null case: Never opens or duration exceeds slot
		{"10:00-11:00 for 5h", "10:00-11:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), 5 * time.Hour, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oh := Parse(tt.expression)
			got := oh.GetTimeToOpenForDuration(tt.dateTime, tt.duration)
			if (got == nil && tt.expected != nil) || (got != nil && tt.expected == nil) {
				t.Errorf("Parse(%q).GetTimeToOpenForDuration(%v, %v) = %v, want %v", tt.expression, tt.dateTime, tt.duration, got, tt.expected)
			} else if got != nil && tt.expected != nil && *got != *tt.expected {
				t.Errorf("Parse(%q).GetTimeToOpenForDuration(%v, %v) = %v, want %v", tt.expression, tt.dateTime, tt.duration, *got, *tt.expected)
			}
		})
	}
}

func TestWhen(t *testing.T) {
	oh := Parse("Mo 10:00-15:00")
	now := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	when := oh.When(now, 4*time.Hour)
	if when == nil || !when.Equal(now) {
		t.Errorf("When expected %v, got %v", now, when)
	}

	// Request 10h duration (impossible in a 5h slot)
	whenNone := oh.When(now, 10*time.Hour)
	if whenNone != nil {
		t.Errorf("When expected nil, got %v", whenNone)
	}
}

func TestNextDurAndNextDate(t *testing.T) {
	oh := Parse("Mo 08:00-18:00")
	tBefore := time.Date(2026, 5, 18, 7, 0, 0, 0, time.UTC)
	isOpen, dur := oh.NextDur(tBefore)
	if isOpen || dur != time.Hour {
		t.Errorf("NextDur before open: got isOpen=%v, dur=%v; want false, 1h", isOpen, dur)
	}
	isOpen, nextDate := oh.NextDate(tBefore)
	expectedOpenTime := time.Date(2026, 5, 18, 8, 0, 0, 0, time.UTC)
	if isOpen || !nextDate.Equal(expectedOpenTime) {
		t.Errorf("NextDate before open: got isOpen=%v, date=%v; want false, %v", isOpen, nextDate, expectedOpenTime)
	}

	tInside := time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC)
	isOpen, dur = oh.NextDur(tInside)
	if !isOpen || dur != 9*time.Hour {
		t.Errorf("NextDur during open: got isOpen=%v, dur=%v; want true, 9h", isOpen, dur)
	}
}

func TestJSONSerialization(t *testing.T) {
	expressions := []string{
		"Mo-Fr 08:00-17:00",
		"24/7",
		"Mo-Su 00:00-24:00; Tu 12:00-13:00 off",
	}

	for _, expr := range expressions {
		t.Run(expr, func(t *testing.T) {
			orig := Parse(expr)
			data, err := json.Marshal(orig)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			expectedJSON := `"` + expr + `"`
			if string(data) != expectedJSON {
				t.Errorf("json.Marshal = %s, want %s", string(data), expectedJSON)
			}

			var deserialized *OpeningHours
			if err := json.Unmarshal(data, &deserialized); err != nil {
				t.Fatalf("json.Unmarshal failed: %v", err)
			}
			if deserialized.Raw() != expr {
				t.Errorf("deserialized.Raw() = %q, want %q", deserialized.Raw(), expr)
			}
		})
	}
}

func TestWindows(t *testing.T) {
	oh := Parse("Mo 08:00-12:00")
	windows := oh.Windows()
	if len(windows) != 1 {
		t.Fatalf("expected 1 window, got %d", len(windows))
	}
	if windows[0].Start != 8*60 || windows[0].End != 12*60 {
		t.Errorf("unexpected window: %+v", windows[0])
	}
}

func TestAdvancedOSMSyntax(t *testing.T) {
	tests := []struct {
		name       string
		expression string
		dateTime   time.Time
		expected   bool
	}{
		// Spaced day lists
		{"Mo, Tu, We on Monday", "Mo, Tu, We 08:00-12:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), true},
		{"Mo, Tu, We on Tuesday", "Mo, Tu, We 08:00-12:00", time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC), true},
		{"Mo, Tu, We on Wednesday", "Mo, Tu, We 08:00-12:00", time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC), true},
		{"Mo, Tu, We on Thursday", "Mo, Tu, We 08:00-12:00", time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC), false},

		// Spaced day range with dash
		{"Mo - Fr on Monday", "Mo - Fr 08:00-17:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), true},
		{"Mo - Fr on Saturday", "Mo - Fr 08:00-17:00", time.Date(2026, 5, 23, 10, 0, 0, 0, time.UTC), false},

		// Combined range and list: Mo-We, Fr
		{"Mo-We, Fr on Wednesday", "Mo-We, Fr 08:00-17:00", time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC), true},
		{"Mo-We, Fr on Thursday", "Mo-We, Fr 08:00-17:00", time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC), false},
		{"Mo-We, Fr on Friday", "Mo-We, Fr 08:00-17:00", time.Date(2026, 5, 22, 10, 0, 0, 0, time.UTC), true},

		// 3-letter and full day name aliases
		{"Mon-Fri on Monday", "Mon-Fri 08:00-17:00", time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC), true},
		{"Monday-Friday on Friday", "Monday-Friday 08:00-17:00", time.Date(2026, 5, 22, 10, 0, 0, 0, time.UTC), true},
		{"Monday-Friday on Saturday", "Monday-Friday 08:00-17:00", time.Date(2026, 5, 23, 10, 0, 0, 0, time.UTC), false},

		// 00:00-00:00 all day
		{"00:00-00:00 on Monday", "Mo 00:00-00:00", time.Date(2026, 5, 18, 15, 30, 0, 0, time.UTC), true},
		{"00:00-00:00 on Tuesday", "Mo 00:00-00:00", time.Date(2026, 5, 19, 15, 30, 0, 0, time.UTC), false},

		// open keyword
		{"Mo open on Monday", "Mo open", time.Date(2026, 5, 18, 15, 30, 0, 0, time.UTC), true},
		{"Mo open on Tuesday", "Mo open", time.Date(2026, 5, 19, 15, 30, 0, 0, time.UTC), false},
		{"open on Sunday", "open", time.Date(2026, 5, 24, 15, 30, 0, 0, time.UTC), true},

		// off/closed keyword alone
		{"closed on Monday", "closed", time.Date(2026, 5, 18, 15, 30, 0, 0, time.UTC), false},
		{"off on Monday", "off", time.Date(2026, 5, 18, 15, 30, 0, 0, time.UTC), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oh := Parse(tt.expression)
			got := oh.IsOpen(tt.dateTime)
			if got != tt.expected {
				t.Errorf("Parse(%q).IsOpen(%v) = %v, want %v", tt.expression, tt.dateTime, got, tt.expected)
			}
		})
	}
}

func TestSubMinutePrecision(t *testing.T) {
	oh := Parse("Mo 08:00-17:00")

	// 1. GetCurrentShiftEnd with seconds
	tOpen := time.Date(2026, 5, 18, 10, 15, 30, 500, time.UTC)
	expectedEnd := time.Date(2026, 5, 18, 17, 0, 0, 0, time.UTC)
	shiftEnd := oh.GetCurrentShiftEnd(tOpen)
	if shiftEnd == nil || !shiftEnd.Equal(expectedEnd) {
		t.Errorf("GetCurrentShiftEnd(%v) = %v, want %v", tOpen, shiftEnd, expectedEnd)
	}

	// 2. NextDur and NextDate when open (30 seconds until close)
	tNearClose := time.Date(2026, 5, 18, 16, 59, 30, 0, time.UTC)
	isOpen, dur := oh.NextDur(tNearClose)
	if !isOpen || dur != 30*time.Second {
		t.Errorf("NextDur(%v) = (%v, %v), want (true, 30s)", tNearClose, isOpen, dur)
	}
	isOpen, nextDate := oh.NextDate(tNearClose)
	if !isOpen || !nextDate.Equal(expectedEnd) {
		t.Errorf("NextDate(%v) = (%v, %v), want (true, %v)", tNearClose, isOpen, nextDate, expectedEnd)
	}

	// 3. NextDur, NextDate, and GetTimeToOpen when closed (30 seconds until open)
	tNearOpen := time.Date(2026, 5, 18, 7, 59, 30, 0, time.UTC)
	expectedStart := time.Date(2026, 5, 18, 8, 0, 0, 0, time.UTC)
	isOpen, dur = oh.NextDur(tNearOpen)
	if isOpen || dur != 30*time.Second {
		t.Errorf("NextDur(%v) = (%v, %v), want (false, 30s)", tNearOpen, isOpen, dur)
	}
	isOpen, nextDate = oh.NextDate(tNearOpen)
	if isOpen || !nextDate.Equal(expectedStart) {
		t.Errorf("NextDate(%v) = (%v, %v), want (false, %v)", tNearOpen, isOpen, nextDate, expectedStart)
	}
	timeToOpen := oh.GetTimeToOpen(tNearOpen)
	if timeToOpen == nil || *timeToOpen != 30*time.Second {
		t.Errorf("GetTimeToOpen(%v) = %v, want 30s", tNearOpen, timeToOpen)
	}

	// 4. GetTimeToOpenForDuration and When with sub-minute precision
	// Only 30 seconds left before close, request 1 minute -> must wait until next week Monday 08:00
	waitDur := oh.GetTimeToOpenForDuration(tNearClose, 1*time.Minute)
	expectedWait := (7*24*time.Hour - 16*time.Hour - 59*time.Minute - 30*time.Second) + 8*time.Hour
	if waitDur == nil || *waitDur != expectedWait {
		t.Errorf("GetTimeToOpenForDuration(%v, 1m) = %v, want %v", tNearClose, waitDur, expectedWait)
	}
	whenDate := oh.When(tNearClose, 1*time.Minute)
	expectedNextOpen := time.Date(2026, 5, 25, 8, 0, 0, 0, time.UTC)
	if whenDate == nil || !whenDate.Equal(expectedNextOpen) {
		t.Errorf("When(%v, 1m) = %v, want %v", tNearClose, whenDate, expectedNextOpen)
	}
}

func TestAddDurationMatchesStdlib(t *testing.T) {
	// addDuration is a hand-inlined replica of time.Time.Add used on the hot
	// NextDate/WhenTime paths; guard it against the standard library so the two
	// stay bit-for-bit identical (wall/ext/loc, not just the displayed time).
	durations := []time.Duration{
		0, 1, time.Second, time.Minute, 37 * time.Minute, 5 * time.Hour,
		90 * time.Minute, 7 * 24 * time.Hour, -time.Minute, -3 * time.Hour,
		time.Duration(1<<62 - 10), time.Duration(-(1 << 62)),
		time.Duration(1<<63 - 1), time.Duration(-1 << 63),
	}
	instants := []time.Time{
		time.Date(2026, 5, 18, 10, 15, 30, 500, time.UTC),
		time.Date(2026, 5, 18, 10, 15, 30, 500, time.Local),
		time.Date(2026, 5, 18, 10, 15, 30, 500, time.FixedZone("X", -8*3600)),
		time.Date(1969, 12, 31, 23, 59, 30, 0, time.UTC),
		time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2100, 12, 31, 23, 59, 59, 999999999, time.UTC),
		time.Now(), // carries a monotonic clock reading
	}
	for _, base := range instants {
		for _, d := range durations {
			got, want := addDuration(base, d), base.Add(d)
			if got != want {
				t.Fatalf("addDuration(%v, %v) = %v, want %v", base, d, got, want)
			}
		}
	}
}

func TestNilSafety(t *testing.T) {
	var nilOH *OpeningHours
	now := time.Now()

	if nilOH.Raw() != "" {
		t.Errorf("expected empty raw for nil")
	}
	if nilOH.String() != "" {
		t.Errorf("expected empty string for nil")
	}
	if nilOH.Windows() != nil {
		t.Errorf("expected nil windows for nil")
	}
	if nilOH.IsOpen(now) {
		t.Errorf("expected false for IsOpen on nil")
	}
	if nilOH.Match(now) {
		t.Errorf("expected false for Match on nil")
	}
	if nilOH.GetCurrentShiftEnd(now) != nil {
		t.Errorf("expected nil for GetCurrentShiftEnd on nil")
	}
	if nilOH.GetTimeToOpen(now) != nil {
		t.Errorf("expected nil for GetTimeToOpen on nil")
	}
	if nilOH.GetTimeToOpenForDuration(now, time.Hour) != nil {
		t.Errorf("expected nil for GetTimeToOpenForDuration on nil")
	}
	if nilOH.When(now, time.Hour) != nil {
		t.Errorf("expected nil for When on nil")
	}
	open, dur := nilOH.NextDur(now)
	if open || dur != 0 {
		t.Errorf("expected false, 0 for NextDur on nil")
	}
	open, nextDate := nilOH.NextDate(now)
	if open || !nextDate.Equal(now) {
		t.Errorf("expected false, now for NextDate on nil")
	}
	data, err := nilOH.MarshalJSON()
	if err != nil || string(data) != "null" {
		t.Errorf("expected null json for nil")
	}
}

func TestConcurrentEvaluations(t *testing.T) {
	expr := "Mo-Fr 08:00-12:00, 13:00-17:00; Sa 08:00-12:00"
	oh := Parse(expr)
	base := time.Date(2026, 5, 18, 0, 0, 0, 0, time.UTC)

	const goroutines = 8
	const iterations = 10000

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				dt := base.Add(time.Duration((g*1000+i)%10080) * time.Minute)
				_ = oh.IsOpen(dt)
				_, _ = oh.TimeToOpen(dt)
			}
		}(g)
	}
	wg.Wait()
}

const benchTarget = 500 * time.Millisecond

// benchMeasure calibrates the number of repetitions of a block until it runs
// for at least target, then measures repeated blocks for at least target again.
// The runner owns its direct inner loop, so the measured region calls the API
// directly rather than through an indirect op(i) call on every operation.
func benchMeasure(base int, target time.Duration, run func(reps int)) (time.Duration, uint64, int) {
	reps := 1
	for {
		t0 := time.Now()
		run(reps)
		el := time.Since(t0)
		if el >= target || reps > (1<<34)/base {
			break
		}
		next := int(float64(reps)*float64(target)/float64(el)) + 1
		if next <= reps {
			next = reps + 1
		}
		reps = next
	}

	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	t0 := time.Now()
	total := 0
	for {
		run(reps)
		total += base * reps
		if time.Since(t0) >= target {
			break
		}
	}
	el := time.Since(t0)
	runtime.ReadMemStats(&m1)
	return el, m1.TotalAlloc - m0.TotalAlloc, total
}

func runIsOpenRolling(oh *OpeningHours, timeline []time.Time, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < len(timeline); i++ {
			_ = oh.IsOpen(timeline[i])
		}
	}
}

func runIsOpenPure(oh *OpeningHours, t time.Time, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_ = oh.IsOpen(t)
		}
	}
}

func runTimeToOpen(oh *OpeningHours, timeline []time.Time, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = oh.TimeToOpen(timeline[i%168])
		}
	}
}

func runTimeToOpenForDuration(oh *OpeningHours, timeline []time.Time, fourHours time.Duration, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = oh.TimeToOpenForDuration(timeline[i%168], fourHours)
		}
	}
}

func runWhenTime(oh *OpeningHours, timeline []time.Time, fourHours time.Duration, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = oh.WhenTime(timeline[i%168], fourHours)
		}
	}
}

func runNextDur(oh *OpeningHours, timeline []time.Time, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = oh.NextDur(timeline[i%168])
		}
	}
}

func runNextDate(oh *OpeningHours, timeline []time.Time, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = oh.NextDate(timeline[i%168])
		}
	}
}

func runParseCached(expr string, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_ = Parse(expr)
		}
	}
}

func runDecodeJSON(data []byte, base, reps int) {
	for r := 0; r < reps; r++ {
		for i := 0; i < base; i++ {
			_, _ = DecodeJSON(data)
		}
	}
}

var stressSink uint64

func runStressParse(pool []string, fixedTime time.Time, reps int) {
	var sum uint64
	for r := 0; r < reps; r++ {
		for _, expr := range pool {
			oh := ParseUncached(expr)
			if oh.IsOpen(fixedTime) {
				sum++
			}
		}
	}
	stressSink += sum
}

func TestRunCSBenchmarkComparison(t *testing.T) {
	fmt.Println("\n========================================================")
	fmt.Println("Running OpeningHours Benchmarks (Full Standard Suite)")
	fmt.Println("========================================================")

	complexExpr := "Mo-Fr 08:00-12:00, 13:00-17:00; Sa 08:00-12:00"
	oh := Parse(complexExpr)
	start := time.Date(2026, 5, 18, 0, 0, 0, 0, time.UTC)
	fixedTime := time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC)
	fourHours := 4 * time.Hour

	// 1. Benchmark IsOpen (Rolling 100k calls). The timeline of successive
	// timestamps is built once up-front so that the per-iteration time.Add cost is
	// not part of the measured region — the timing reflects IsOpen itself over a
	// rolling set of inputs rather than Go's (comparatively expensive) time.Add.
	rollingCount := 100000
	timeline := make([]time.Time, rollingCount)
	for i := 0; i < rollingCount; i++ {
		timeline[i] = start.Add(time.Duration(i) * time.Minute)
	}
	dur1, bytes1, total1 := benchMeasure(rollingCount, benchTarget, func(reps int) {
		runIsOpenRolling(oh, timeline, reps)
	})
	alloc1 := float64(bytes1) / float64(total1)
	fmt.Printf("1. IsOpen (100k rolling calls):            %4d ms (%.5f us/op, %.1f B/op)\n", dur1.Milliseconds(), float64(dur1.Nanoseconds())/float64(total1)/1000.0, alloc1)

	// 2. Benchmark IsOpen (Pure 1M calls with fixed timestamp)
	dur2, bytes2, total2 := benchMeasure(1_000_000, benchTarget, func(reps int) {
		runIsOpenPure(oh, fixedTime, 1_000_000, reps)
	})
	alloc2 := float64(bytes2) / float64(total2)
	fmt.Printf("2. IsOpen (1M pure calls):                 %4d ms (%.5f us/op, %.1f B/op)\n", dur2.Milliseconds(), float64(dur2.Nanoseconds())/float64(total2)/1000.0, alloc2)

	// Precalculate the 168-hour timeline once up-front so that Go's time.Add cost
	// is not measured inside the query benchmarks (matching timeline 1 above).
	hourTimeline := make([]time.Time, 168)
	for i := 0; i < 168; i++ {
		hourTimeline[i] = start.Add(time.Duration(i) * time.Hour)
	}

	queryBase := 10000

	// 3. Benchmark GetTimeToOpen / TimeToOpen (10k calls)
	dur3, bytes3, total3 := benchMeasure(queryBase, benchTarget, func(reps int) {
		runTimeToOpen(oh, hourTimeline, queryBase, reps)
	})
	alloc3 := float64(bytes3) / float64(total3)
	fmt.Printf("3. TimeToOpen (%dk zero-alloc calls):      %4d ms (%.5f us/op, %.1f B/op)\n", total3/1000, dur3.Milliseconds(), float64(dur3.Nanoseconds())/float64(total3)/1000.0, alloc3)

	// 4. Benchmark GetTimeToOpenForDuration / TimeToOpenForDuration 4h (10k calls)
	dur4, bytes4, total4 := benchMeasure(queryBase, benchTarget, func(reps int) {
		runTimeToOpenForDuration(oh, hourTimeline, fourHours, queryBase, reps)
	})
	alloc4 := float64(bytes4) / float64(total4)
	fmt.Printf("4. TimeToOpenForDuration 4h (%dk calls):   %4d ms (%.5f us/op, %.1f B/op)\n", total4/1000, dur4.Milliseconds(), float64(dur4.Nanoseconds())/float64(total4)/1000.0, alloc4)

	// 5. Benchmark When / WhenTime 4h (10k calls)
	dur5, bytes5, total5 := benchMeasure(queryBase, benchTarget, func(reps int) {
		runWhenTime(oh, hourTimeline, fourHours, queryBase, reps)
	})
	alloc5 := float64(bytes5) / float64(total5)
	fmt.Printf("5. WhenTime 4h (%dk calls):                %4d ms (%.5f us/op, %.1f B/op)\n", total5/1000, dur5.Milliseconds(), float64(dur5.Nanoseconds())/float64(total5)/1000.0, alloc5)

	// 6. Benchmark NextDur (10k calls)
	dur6, bytes6, total6 := benchMeasure(queryBase, benchTarget, func(reps int) {
		runNextDur(oh, hourTimeline, queryBase, reps)
	})
	alloc6 := float64(bytes6) / float64(total6)
	fmt.Printf("6. NextDur (%dk calls):                    %4d ms (%.5f us/op, %.1f B/op)\n", total6/1000, dur6.Milliseconds(), float64(dur6.Nanoseconds())/float64(total6)/1000.0, alloc6)

	// 7. Benchmark NextDate (10k calls)
	dur7, bytes7, total7 := benchMeasure(queryBase, benchTarget, func(reps int) {
		runNextDate(oh, hourTimeline, queryBase, reps)
	})
	alloc7 := float64(bytes7) / float64(total7)
	fmt.Printf("7. NextDate (%dk calls):                   %4d ms (%.5f us/op, %.1f B/op)\n", total7/1000, dur7.Milliseconds(), float64(dur7.Nanoseconds())/float64(total7)/1000.0, alloc7)

	// 8. Benchmark Parse (Cached 1k calls)
	dur8, bytes8, total8 := benchMeasure(10000, benchTarget, func(reps int) {
		runParseCached(complexExpr, 10000, reps)
	})
	alloc8 := float64(bytes8) / float64(total8)
	fmt.Printf("8. Parse Cached (%dk calls):               %4d ms (%.5f us/op, %.1f B/op)\n", total8/1000, dur8.Milliseconds(), float64(dur8.Nanoseconds())/float64(total8)/1000.0, alloc8)

	// 9. Benchmark JSON Deserialization (1k calls)
	jsonData := []byte(`"` + complexExpr + `"`)
	dur9, bytes9, total9 := benchMeasure(10000, benchTarget, func(reps int) {
		runDecodeJSON(jsonData, 10000, reps)
	})
	alloc9 := float64(bytes9) / float64(total9)
	fmt.Printf("9. JSON Deserialize (%dk calls):           %4d ms (%.5f us/op, %.1f B/op)\n", total9/1000, dur9.Milliseconds(), float64(dur9.Nanoseconds())/float64(total9)/1000.0, alloc9)

	// 10. Simulation Stress Test (5,000 unique objects): precomputed distinct
	// expressions parsed through the uncached parser, each followed by one
	// representative IsOpen query at the fixed Monday 10:00 timestamp.
	stressPool := make([]string, 5000)
	for i := range stressPool {
		hStart := 6 + (i % 12)
		mStart := (i / 12) % 60
		hEnd := 18 + (i/720)%5
		mEnd := (i / 3600) % 60
		stressPool[i] = fmt.Sprintf("Mo-Fr %02d:%02d-%02d:%02d", hStart, mStart, hEnd, mEnd)
	}
	dur10, bytes10, total10 := benchMeasure(5000, benchTarget, func(reps int) {
		runStressParse(stressPool, fixedTime, reps)
	})
	alloc10 := float64(bytes10) / float64(total10)
	fmt.Printf("10. Stress Test (%d unique objects):      %4d ms (%.3f us/obj, %.1f B/obj)\n", len(stressPool), dur10.Milliseconds(), float64(dur10.Nanoseconds())/float64(total10)/1000.0, alloc10)
	fmt.Println("========================================================")
}

func timePtr(t time.Time) *time.Time {
	return &t
}

func durPtr(d time.Duration) *time.Duration {
	return &d
}

// ====================================================================
// Standard Go Benchmarks
// ====================================================================

func BenchmarkParse_Uncached(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rules := [...]openingRule{
			parseOpeningRule("mo-fr 08:00-12:00, 13:00-17:00"),
			parseOpeningRule("sa 08:00-12:00"),
		}
		_ = bakeRules(rules[:])
	}
}

func BenchmarkParse_Interned(b *testing.B) {
	expr := "mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00"
	_ = Parse(expr)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Parse(expr)
	}
}

func BenchmarkIsOpen(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = oh.IsOpen(t)
	}
}

func BenchmarkGetTimeToOpen(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = oh.GetTimeToOpen(t)
	}
}

func BenchmarkTimeToOpen(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = oh.TimeToOpen(t)
	}
}

func BenchmarkWhen(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	dur := 3 * time.Hour
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = oh.When(t, dur)
	}
}

func BenchmarkWhenTime(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	dur := 3 * time.Hour
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = oh.WhenTime(t, dur)
	}
}

func BenchmarkGetTimeToOpenForDuration(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	dur := 3 * time.Hour
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = oh.GetTimeToOpenForDuration(t, dur)
	}
}

func BenchmarkTimeToOpenForDuration(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	dur := 3 * time.Hour
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = oh.TimeToOpenForDuration(t, dur)
	}
}

func BenchmarkNextDur(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = oh.NextDur(t)
	}
}

func BenchmarkNextDate(b *testing.B) {
	oh := Parse("mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00")
	t := time.Date(2026, 5, 18, 11, 0, 0, 0, time.UTC)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = oh.NextDate(t)
	}
}

func BenchmarkJSONDeserialize(b *testing.B) {
	expr := "mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00"
	jsonData := []byte(`"` + expr + `"`)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var deserialized *OpeningHours
		_ = json.Unmarshal(jsonData, &deserialized)
	}
}

func mondayTestTime() time.Time {
	return time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC)
}

func TestDecodeExpression(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"plain", `"Mo-Fr 08:00-17:00"`, "Mo-Fr 08:00-17:00", false},
		{"escaped quote", `"Mo 08:00-12:00, 13:00-17:00\" "`, "Mo 08:00-12:00, 13:00-17:00\" ", false},
		{"escaped backslash", `"a\\b"`, `a\b`, false},
		{"escaped slash", `"a\/b"`, "a/b", false},
		{"escaped newline", `"a\nb"`, "a\nb", false},
		{"unicode", `"caf\u00e9"`, "café", false},
		{"empty string", `""`, "", false},
		{"24-7", `"24/7"`, "24/7", false},
		// Errors
		{"not a string (object)", `{}`, "", true},
		{"not a string (number)", `123`, "", true},
		{"unterminated", `"abc`, "", true},
		{"trailing garbage", `"abc"x`, "", true},
		{"trailing garbage after escape", `"a\nb"x`, "", true},
		{"bad escape", `"a\xb"`, "", true},
		{"bad unicode", `"a\uZZZZ"`, "", true},
		{"lone surrogate", `"\ud800"`, "", true},
		{"control char", "\"a\x01b\"", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := decodeExpression([]byte(c.in))
			if c.wantErr {
				if err == nil {
					t.Fatalf("decodeExpression(%q) expected error, got %q", c.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeExpression(%q) unexpected error: %v", c.in, err)
			}
			if got != c.want {
				t.Fatalf("decodeExpression(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestDecodeJSON(t *testing.T) {
	oh, err := DecodeJSON([]byte(`"Mo-Fr 08:00-17:00"`))
	if err != nil {
		t.Fatalf("DecodeJSON error: %v", err)
	}
	if oh == nil || oh.Raw() != "Mo-Fr 08:00-17:00" {
		t.Fatalf("DecodeJSON plain: got %v", oh)
	}
	if !oh.IsOpen(mondayTestTime()) {
		t.Fatalf("DecodeJSON result not open Mon 10:00")
	}
	// Repeated decode returns the shared interned instance.
	oh2, _ := DecodeJSON([]byte(`"Mo-Fr 08:00-17:00"`))
	if oh2 != oh {
		t.Fatalf("DecodeJSON should return the shared interned instance")
	}
	// Escaped string goes through the unescape path and does not panic.
	_, err = DecodeJSON([]byte(`"Mo 08:00-12:00\" "`))
	if err != nil {
		t.Fatalf("DecodeJSON escaped errored: %v", err)
	}
	// Malformed returns an error.
	if _, err := DecodeJSON([]byte(`"unterminated`)); err == nil {
		t.Fatalf("DecodeJSON should error on malformed JSON")
	}
	if _, err := DecodeJSON([]byte(`null`)); err == nil {
		t.Fatalf("DecodeJSON should error on null (not a string)")
	}
}

func BenchmarkDecodeJSON(b *testing.B) {
	data := []byte(`"mo-fr 08:00-12:00, 13:00-17:00; sa 08:00-12:00"`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = DecodeJSON(data)
	}
}
