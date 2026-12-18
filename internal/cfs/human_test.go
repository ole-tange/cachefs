package cfs

import "testing"

func TestHumanRate(t *testing.T) {
	for _, c := range []struct {
		r    float64
		want string
	}{
		{0, "0B/s"}, {5, "5B/s"}, {1234, "1234B/s"}, {9999.4, "9999B/s"},
		{9999.6, "10.0KB/s"}, {12345, "12.3KB/s"}, {99949, "99.9KB/s"},
		{99960, "100KB/s"}, {123456, "123KB/s"}, {521e3, "521KB/s"},
		{1234e3, "1234KB/s"}, {12.34e6, "12.3MB/s"}, {500e6, "500MB/s"},
		{2.5e9, "2500MB/s"},
	} {
		if got := humanRate(c.r); got != c.want {
			t.Errorf("humanRate(%v) = %q, want %q", c.r, got, c.want)
		}
	}
}

func TestHumanSize(t *testing.T) {
	for _, c := range []struct {
		n    float64
		want string
	}{
		{1234, "1234"}, {12.3 * 1024, "12.3K"}, {210 << 20, "210M"},
		{1.2 * (1 << 30), "1229M"}, {12.3 * (1 << 30), "12.3G"},
	} {
		if got := humanSize(c.n); got != c.want {
			t.Errorf("humanSize(%v) = %q, want %q", c.n, got, c.want)
		}
	}
}
