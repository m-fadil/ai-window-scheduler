package provider

import "testing"

func TestFormatInt(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := FormatInt(in); got != want {
			t.Fatalf("%d -> %s", in, got)
		}
	}
}
