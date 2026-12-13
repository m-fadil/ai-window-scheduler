package schedule

import (
	"testing"
	"time"
	_ "time/tzdata"
)

var jkt = time.FixedZone("WIB", 7*3600)

func ts(day, clock string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-11-"+day+" "+clock, jkt)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParse(t *testing.T) {
	got, err := Parse(" 13:00 , 07:59,13:00")
	if err != nil || Label(got) != "07:59,13:00" {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{
		"", "7", "24:00", "12:60", "ab:cd", "07:59,", "7:00", "01:2", "007:00",
		"+7:00", "-0:00", "07:+1", "07:-0", "07: 1", "０７:００", "09:00,1:00",
	} {
		if _, err := Parse(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestNextAndLatest(t *testing.T) {
	times, _ := Parse("07:59,13:00")
	if got := Next(ts("03", "14:00:00"), jkt, times); !got.Equal(ts("04", "07:59:00")) {
		t.Fatalf("next after last slot: %v", got)
	}
	if got := Next(ts("03", "07:59:00"), jkt, times); !got.Equal(ts("03", "13:00:00")) {
		t.Fatalf("next is strictly after now: %v", got)
	}
	if got := Latest(ts("03", "07:00:00"), jkt, times); !got.Equal(ts("02", "13:00:00")) {
		t.Fatalf("latest before first slot: %v", got)
	}
	if got := Latest(ts("03", "13:00:00"), jkt, times); !got.Equal(ts("03", "13:00:00")) {
		t.Fatalf("latest includes now: %v", got)
	}
}

func TestSlotsAcrossTransitions(t *testing.T) {
	for _, tc := range []struct {
		name, zone, times, now, latest, next string
	}{
		{
			"spring gap between valid slots", "America/New_York", "01:45,02:30,03:00",
			"2026-03-08T01:50:00-05:00", "2026-03-08T01:45:00-05:00", "2026-03-08T03:00:00-04:00",
		},
		{
			"only slot tomorrow is missing", "America/New_York", "02:30",
			"2026-03-07T03:00:00-05:00", "2026-03-07T02:30:00-05:00", "2026-03-09T02:30:00-04:00",
		},
		{
			"only slot yesterday is missing", "America/New_York", "02:30",
			"2026-03-09T01:00:00-04:00", "2026-03-07T02:30:00-05:00", "2026-03-09T02:30:00-04:00",
		},
		{
			"first occurrence is inclusive", "Europe/Berlin", "02:30",
			"2026-10-25T02:30:00+02:00", "2026-10-25T02:30:00+02:00", "2026-10-26T02:30:00+01:00",
		},
		{
			"second occurrence before repeated slot", "America/New_York", "01:00,01:45,02:00",
			"2026-11-01T01:10:00-05:00", "2026-11-01T01:45:00-04:00", "2026-11-01T02:00:00-05:00",
		},
		{
			"half hour rollback", "Australia/Lord_Howe", "01:45,02:00",
			"2026-04-05T01:45:00+10:30", "2026-04-05T01:45:00+11:00", "2026-04-05T02:00:00+10:30",
		},
		{
			"half hour gap", "Australia/Lord_Howe", "01:59,02:15,02:45",
			"2026-10-04T02:30:00+11:00", "2026-10-04T01:59:00+10:30", "2026-10-04T02:45:00+11:00",
		},
		{
			"rollback into previous date", "America/St_Johns", "00:00,00:01,23:30",
			"2009-10-31T23:15:00-03:30", "2009-11-01T00:00:00-02:30", "2009-11-01T00:01:00-03:30",
		},
		{
			"skipped date", "Pacific/Apia", "00:00,23:45",
			"2011-12-29T23:50:00-10:00", "2011-12-29T23:45:00-10:00", "2011-12-31T00:00:00+14:00",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			times, err := Parse(tc.times)
			if err != nil {
				t.Fatal(err)
			}
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := Latest(now, loc, times).Format(time.RFC3339); got != tc.latest {
				t.Errorf("latest = %s, want %s", got, tc.latest)
			}
			if got := Next(now, loc, times).Format(time.RFC3339); got != tc.next {
				t.Errorf("next = %s, want %s", got, tc.next)
			}
		})
	}
}
