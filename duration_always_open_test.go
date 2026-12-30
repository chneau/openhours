package openhours

import (
	"testing"
	"time"
)

func TestLongDurationAvailability(t *testing.T) {
	now := time.Date(2026, 5, 18, 10, 0, 0, 123, time.UTC)
	for _, parser := range []struct {
		name  string
		parse func(string) *OpeningHours
	}{{"cached", Parse}, {"uncached", ParseUncached}} {
		for _, tc := range []struct {
			expression string
			want       bool
		}{
			{"24/7", true},
			{"Mo-Su 00:00-24:00", true},
			{"Mo-Fr 09:00-17:00", false},
			{"24/7; Tu 12:00-13:00 off", false},
			{"24/7 closed", false},
			{"", false},
		} {
			t.Run(parser.name+"/"+tc.expression, func(t *testing.T) {
				oh := parser.parse(tc.expression)
				for _, now := range []time.Time{now, now.In(time.FixedZone("local", 19800))} {
					for _, duration := range []time.Duration{168 * time.Hour, 168*time.Hour + time.Nanosecond, 169 * time.Hour, time.Duration(1<<63 - 1)} {
						if got, ok := oh.TimeToOpenForDuration(now, duration); ok != tc.want || (ok && got != 0) {
							t.Errorf("TimeToOpenForDuration(%v) = (%v, %v), want (0, %v)", duration, got, ok, tc.want)
						}
						if got := oh.GetTimeToOpenForDuration(now, duration); (got != nil) != tc.want || (got != nil && *got != 0) {
							t.Errorf("GetTimeToOpenForDuration(%v) = %v, want available=%v with zero wait", duration, got, tc.want)
						}
						if got, ok := oh.WhenTime(now, duration); ok != tc.want || (ok && !got.Equal(now)) {
							t.Errorf("WhenTime(%v) = (%v, %v), want available=%v at now", duration, got, ok, tc.want)
						}
						if got := oh.When(now, duration); (got != nil) != tc.want || (got != nil && !got.Equal(now)) {
							t.Errorf("When(%v) = %v, want available=%v at now", duration, got, tc.want)
						}
					}
				}
			})
		}
	}
}
