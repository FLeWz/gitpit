package repo

import (
	"net/url"
	"regexp"
	"strings"

	"gitpit/internal/user"
)

const (
	MaxWebsite = 255
	MaxTopics  = 20
)

// TopicRe is the shape of one topic; global search parses `topic:` with the same rule.
var TopicRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,34}$`)

// ValidWebsite accepts "" or an http(s) URL with a host (max 255 bytes, no spaces/control chars); it is stored as given.
func ValidWebsite(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	bad := err != nil || len(s) > MaxWebsite || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == ""
	if !bad {
		for _, c := range s {
			bad = bad || c <= ' ' || c == 0x7f
		}
	}
	if bad {
		return user.InvalidError("website must be an http:// or https:// URL (max 255 characters)")
	}
	return nil
}

// ParseTopics splits a comma/space separated list, lowercases, de-duplicates and validates it.
func ParseTopics(s string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if !TopicRe.MatchString(t) {
			return nil, user.InvalidError("topic " + `"` + t + `"` + " is invalid: use lowercase letters, digits and hyphens, starting with a letter or digit (max 35 characters)")
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) > MaxTopics {
		return nil, user.InvalidError("at most 20 topics")
	}
	return out, nil
}
