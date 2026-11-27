package web

import "testing"

func TestHumanBytes(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{
		{uint64(0), "0 B"}, {uint64(1023), "1023 B"}, {uint64(1024), "1.0 KiB"}, {int64(1536), "1.5 KiB"},
		{uint64(5 << 20), "5.0 MiB"}, {int64(3 << 30), "3.0 GiB"}, {uint64(1<<20 - 1), "1024.0 KiB"}, {"x", "x"},
	} {
		if got := humanBytes(c.in); got != c.want {
			t.Errorf("humanBytes(%v)=%q want %q", c.in, got, c.want)
		}
	}
}
