// Package schedule computes daily slot times in a fixed time zone.
package schedule

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Clock is a wall-clock time of day.
type Clock struct{ Hour, Minute int }

func (c Clock) String() string { return fmt.Sprintf("%02d:%02d", c.Hour, c.Minute) }

// Parse reads "HH:MM,HH:MM" into sorted, de-duplicated clocks.
func Parse(raw string) ([]Clock, error) {
	seen := map[Clock]bool{}
	var out []Clock
	for _, entry := range strings.Split(raw, ",") {
		h, m, ok := strings.Cut(strings.TrimSpace(entry), ":")
		hour, errH := strconv.Atoi(h)
		minute, errM := strconv.Atoi(m)
		if !ok || errH != nil || errM != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
			return nil, fmt.Errorf("invalid times %q (expected HH:MM,HH:MM)", raw)
		}
		c := Clock{hour, minute}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Hour*60+out[i].Minute < out[j].Hour*60+out[j].Minute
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

func at(day time.Time, c Clock, loc *time.Location) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), c.Hour, c.Minute, 0, 0, loc)
}

// Next returns the first slot strictly after now.
func Next(now time.Time, loc *time.Location, times []Clock) time.Time {
	now = now.In(loc)
	for _, day := range []time.Time{now, now.AddDate(0, 0, 1)} {
		for _, c := range times {
			if t := at(day, c, loc); t.After(now) {
				return t
			}
		}
	}
	return time.Time{}
}

// Latest returns the most recent slot at or before now.
func Latest(now time.Time, loc *time.Location, times []Clock) time.Time {
	now = now.In(loc)
	for _, day := range []time.Time{now, now.AddDate(0, 0, -1)} {
		for i := len(times) - 1; i >= 0; i-- {
			if t := at(day, times[i], loc); !t.After(now) {
				return t
			}
		}
	}
	return time.Time{}
}
