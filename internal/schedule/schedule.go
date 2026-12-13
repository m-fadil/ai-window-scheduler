// Package schedule computes daily slot times in a fixed time zone.
package schedule

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Clock is a wall-clock time of day.
type Clock struct{ Hour, Minute int }

func (c Clock) String() string { return fmt.Sprintf("%02d:%02d", c.Hour, c.Minute) }

func (c Clock) sinceMidnight() time.Duration {
	return time.Duration(c.Hour*60+c.Minute) * time.Minute
}

// Parse reads "HH:MM,HH:MM" into sorted, de-duplicated clocks.
func Parse(raw string) ([]Clock, error) {
	seen := map[Clock]bool{}
	var out []Clock
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		parsed, err := time.Parse("15:04", entry)
		// The Go layout also accepts single-digit hours.
		if err != nil || len(entry) != len("15:04") {
			return nil, fmt.Errorf("invalid times %q (expected HH:MM,HH:MM)", raw)
		}
		c := Clock{parsed.Hour(), parsed.Minute()}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].sinceMidnight() < out[j].sinceMidnight()
	})
	return out, nil
}

// Label formats clocks as "HH:MM,HH:MM".
func Label(times []Clock) string {
	parts := make([]string, len(times))
	for i, c := range times {
		parts[i] = c.String()
	}
	return strings.Join(parts, ",")
}

// Next returns the first slot strictly after now. Gaps have no slot and
// repeated wall times run only on their first occurrence.
func Next(now time.Time, loc *time.Location, times []Clock) time.Time {
	return adjacent(now.In(loc).Add(time.Nanosecond), times, true)
}

// Latest returns the most recent slot at or before now, using the same
// gap and fold rules as Next.
func Latest(now time.Time, loc *time.Location, times []Clock) time.Time {
	return adjacent(now.In(loc), times, false)
}

// Search one constant-offset interval at a time. Crossing a transition
// restarts the search on the other side, even if the calendar date changed.
func adjacent(cursor time.Time, times []Clock, forward bool) time.Time {
	if len(times) == 0 {
		return time.Time{}
	}
	for {
		start, end := cursor.ZoneBounds()
		first := start
		if !start.IsZero() {
			// A rollback repeats the preceding wall times at the start
			// of this interval. Exclude that entire prefix in both directions.
			_, before := start.Add(-time.Second).Zone()
			_, after := cursor.Zone()
			if before > after {
				first = start.Add(time.Duration(before-after) * time.Second)
				if forward && cursor.Before(first) {
					cursor = first
				}
			}
		}
		slot := atOffset(cursor, times, forward)
		if forward && end.After(cursor) && !slot.Before(end) {
			cursor = end
			continue
		}
		if !forward && !start.IsZero() && slot.Before(first) {
			cursor = start.Add(-time.Nanosecond)
			continue
		}
		return slot
	}
}

// atOffset finds the nearest slot, inclusive, assuming the offset stays
// constant. Only under that assumption are wall days exactly 24 hours.
func atOffset(cursor time.Time, times []Clock, forward bool) time.Time {
	h, m, s := cursor.Clock()
	elapsed := time.Duration(h*3600+m*60+s)*time.Second + time.Duration(cursor.Nanosecond())
	i := sort.Search(len(times), func(i int) bool {
		at := times[i].sinceMidnight()
		return at > elapsed || (forward && at == elapsed)
	})
	if !forward {
		i--
	}
	switch {
	case i < 0:
		return cursor.Add(times[len(times)-1].sinceMidnight() - elapsed - 24*time.Hour)
	case i == len(times):
		return cursor.Add(times[0].sinceMidnight() - elapsed + 24*time.Hour)
	default:
		return cursor.Add(times[i].sinceMidnight() - elapsed)
	}
}
