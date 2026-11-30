package pages

import (
	"net"
	"path"
	"regexp"
	"strings"
)

// CleanPath turns the URL path below the repo ("" , "/", "/a/b.html", "/x/") into a relative path of safe
// segments. dir reports a trailing slash ("/" counts, "" does not). ok=false means "never serve":
// ".." or "." segments, backslashes, NUL/control chars, anything starting with "." (so .git, .env ...)
// except a leading ".well-known". The input is the ONCE-decoded URL path; it is never decoded again, so
// %252e%252e stays a harmless literal file name.
func CleanPath(p string) (rel string, dir, ok bool) {
	if len(p) > 2048 || strings.ContainsAny(p, "\\\x00") || hasCtl(p) {
		return "", false, false
	}
	dir = strings.HasSuffix(p, "/")
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s == "" {
			continue
		}
		if s == "." || s == ".." || (strings.HasPrefix(s, ".") && !(len(segs) == 0 && s == ".well-known")) {
			return "", false, false
		}
		segs = append(segs, s)
	}
	if len(segs) > 64 {
		return "", false, false
	}
	return strings.Join(segs, "/"), dir, true
}

// join places rel inside folder ("/" or "/docs"); both are already clean, so the result cannot leave folder.
func join(folder, rel string) string {
	return strings.TrimPrefix(path.Join(folder, rel), "/")
}

var ctypes = map[string]string{
	"html": "text/html", "htm": "text/html", "css": "text/css", "js": "text/javascript", "mjs": "text/javascript",
	"json": "application/json", "map": "application/json", "webmanifest": "application/manifest+json",
	"svg": "image/svg+xml", "png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg", "gif": "image/gif",
	"webp": "image/webp", "avif": "image/avif", "ico": "image/x-icon", "woff2": "font/woff2", "woff": "font/woff",
	"ttf": "font/ttf", "otf": "font/otf", "txt": "text/plain", "md": "text/markdown", "csv": "text/csv",
	"xml": "application/xml", "wasm": "application/wasm", "pdf": "application/pdf", "mp4": "video/mp4",
	"webm": "video/webm", "mp3": "audio/mpeg", "ogg": "audio/ogg", "wav": "audio/wav", "zip": "application/zip",
}

// ContentType is chosen by extension only (never sniffed); unknown is application/octet-stream.
func ContentType(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	t, ok := ctypes[ext]
	switch {
	case !ok:
		return "application/octet-stream"
	case strings.HasPrefix(t, "text/") || t == "application/json" || t == "application/xml" || t == "text/javascript":
		return t + "; charset=utf-8"
	}
	return t
}

var ownerRe = regexp.MustCompile(`^[a-z0-9_-]{1,39}$`)

// HostOwner classifies a Host header against the pages domain: match is true for the domain itself and
// any subdomain of it (those hosts must never reach the app); owner is set only for exactly
// <valid-username-label>.<domain>. Port and case are ignored.
func HostOwner(host, domain string) (owner string, match bool) {
	if domain == "" {
		return "", false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == domain {
		return "", true
	}
	label, ok := strings.CutSuffix(host, "."+domain)
	if !ok {
		return "", false
	}
	if ownerRe.MatchString(label) {
		return label, true
	}
	return "", true
}
