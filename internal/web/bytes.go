package web

import "fmt"

// humanBytes formats a byte count with binary units: 1536 -> "1.5 KiB".
func humanBytes(n any) string {
	var v float64
	switch x := n.(type) {
	case int:
		v = float64(x)
	case int64:
		v = float64(x)
	case uint64:
		v = float64(x)
	case uint:
		v = float64(x)
	case float64:
		v = x
	default:
		return fmt.Sprint(n)
	}
	if v < 1024 {
		return fmt.Sprintf("%d B", int64(v))
	}
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB", "PiB"} {
		v /= 1024
		if v < 1024 || u == "PiB" {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return ""
}
