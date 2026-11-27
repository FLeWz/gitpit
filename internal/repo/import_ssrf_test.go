package repo

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestImportTarget(t *testing.T) {
	resolveHost = func(_ context.Context, h string) ([]netip.Addr, error) {
		switch h {
		case "pub.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "mixed.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.5")}, nil
		case "lan.example":
			return []netip.Addr{netip.MustParseAddr("192.168.1.9")}, nil
		}
		return nil, errors.New("nxdomain")
	}
	bad := []string{
		"http://127.0.0.1/x", "http://127.255.0.1/x", "http://10.1.2.3/x", "http://172.16.0.1/x", "http://172.31.255.255/x",
		"http://192.168.0.1/x", "http://169.254.169.254/x", "http://100.64.0.1/x", "http://100.127.255.255/x", "http://0.0.0.0/x",
		"http://224.0.0.1/x", "http://[::1]/x", "http://[::]/x", "http://[fc00::1]/x", "http://[fd00:ec2::254]/x", "http://[fe80::1]/x",
		"http://[::ffff:127.0.0.1]/x", "http://[::ffff:10.0.0.1]/x", "http://[::ffff:7f00:1]/x",
		"http://2130706433/x", "http://0x7f000001/x", "http://0x7f.0.0.1/x", "http://0177.0.0.1/x", "http://127.1/x", "http://localhost.0x7f/x",
		"http://example.com@127.0.0.1/x", // userinfo trick: the real host is 127.0.0.1
		"http://mixed.example/x", "http://lan.example/x", "http://nx.example/x",
		"http://pub.example:22/x", "http://pub.example:8080/x", "git://127.0.0.1/x",
	}
	for _, u := range bad {
		if _, _, err := importTarget(t.Context(), u, false); err == nil {
			t.Errorf("%s must be rejected", u)
		}
	}
	if _, err := ParseImportURL("http://user:pw@pub.example/x"); err == nil {
		t.Error("credentials in the URL must still be rejected")
	}

	u, args, err := importTarget(t.Context(), "https://pub.example/r.git", false)
	if err != nil || u != "https://pub.example/r.git" {
		t.Fatal(u, err)
	}
	if j := strings.Join(args, " "); !strings.Contains(j, "http.followRedirects=false") || !strings.Contains(j, "http.curloptResolve=pub.example:443:93.184.216.34") {
		t.Fatalf("args: %v", args)
	}
	u, _, err = importTarget(t.Context(), "git://pub.example/r.git", false)
	if err != nil || u != "git://93.184.216.34/r.git" {
		t.Fatal(u, err)
	}
	// escape hatch: internal host and odd port allowed, redirects still off
	_, args, err = importTarget(t.Context(), "http://lan.example:3000/r.git", true)
	if err != nil || !strings.Contains(strings.Join(args, " "), "http.followRedirects=false") || !strings.Contains(strings.Join(args, " "), "lan.example:3000:192.168.1.9") {
		t.Fatal(args, err)
	}
}
