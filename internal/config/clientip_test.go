package config

import (
	"net/http"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted, err := ParsePrefixes("172.16.0.0/12, 10.0.0.1, fd00::/8")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, peer, xff, real, want string
	}{
		{"no proxy", "203.0.113.5:1", "", "", "203.0.113.5"},
		{"untrusted peer spoofing xff", "203.0.113.5:1", "1.2.3.4", "5.6.7.8", "203.0.113.5"},
		{"trusted, single", "172.17.0.2:1", "198.51.100.7", "", "198.51.100.7"},
		{"trusted exact ip", "10.0.0.1:1", "198.51.100.7", "", "198.51.100.7"},
		{"client-forged left entry ignored", "172.17.0.2:1", "6.6.6.6, 198.51.100.7", "", "198.51.100.7"},
		{"multi hop skips trusted", "172.17.0.2:1", "198.51.100.7, 172.20.0.3, 10.0.0.1", "", "198.51.100.7"},
		{"x-real-ip fallback", "172.17.0.2:1", "", "198.51.100.9", "198.51.100.9"},
		{"all hops trusted -> real-ip", "172.17.0.2:1", "172.20.0.3", "198.51.100.9", "198.51.100.9"},
		{"nothing -> peer", "172.17.0.2:1", "", "", "172.17.0.2"},
		{"malformed xff -> peer", "172.17.0.2:1", "garbage", "198.51.100.9", "172.17.0.2"},
		{"malformed real-ip -> peer", "172.17.0.2:1", "", "nope", "172.17.0.2"},
		{"ipv6 client /64", "172.17.0.2:1", "2001:db8:1:2:aaaa:bbbb:cccc:dddd", "", "2001:db8:1:2::"},
		{"ipv6 untrusted peer /64", "[2001:db8:9:9:1::5]:1", "1.2.3.4", "", "2001:db8:9:9::"},
		{"ipv6 trusted peer", "[fd00::1]:1", "198.51.100.7", "", "198.51.100.7"},
		{"v4-mapped peer", "[::ffff:172.17.0.2]:1", "198.51.100.7", "", "198.51.100.7"},
		{"bare peer", "203.0.113.5", "", "", "203.0.113.5"},
	} {
		r := &http.Request{RemoteAddr: tc.peer, Header: http.Header{}}
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if tc.real != "" {
			r.Header.Set("X-Real-IP", tc.real)
		}
		if got := ClientIP(r, trusted); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	if got := ClientIP(&http.Request{RemoteAddr: "172.17.0.2:1", Header: http.Header{"X-Forwarded-For": {"1.2.3.4"}}}, nil); got != "172.17.0.2" {
		t.Errorf("empty trust list must ignore headers, got %q", got)
	}
	if _, err := ParsePrefixes("10.0.0.0/8,bogus"); err == nil {
		t.Error("bad entry accepted")
	}
}
