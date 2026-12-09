package schedule

import (
	"testing"
	"time"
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
	for _, bad := range []string{"", "7", "24:00", "12:60", "ab:cd", "07:59,"} {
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
