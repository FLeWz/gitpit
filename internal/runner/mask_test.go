package runner

import (
	"bytes"
	"testing"
)

func TestMaskWriter(t *testing.T) {
	tests := []struct {
		name    string
		secrets []string
		chunks  []string
		want    string
	}{
		{"none", nil, []string{"hello"}, "hello"},
		{"simple", []string{"s3cret"}, []string{"a s3cret b"}, "a [MASKED] b"},
		{"split", []string{"s3cret"}, []string{"a s3", "cr", "et b"}, "a [MASKED] b"},
		{"byte at a time", []string{"abc"}, []string{"x", "a", "b", "c", "y"}, "x[MASKED]y"},
		{"partial at end flushed", []string{"abcdef"}, []string{"xxabc"}, "xxabc"},
		{"false start", []string{"abc"}, []string{"ab", "d abc"}, "abd [MASKED]"},
		{"multiple + overlap longest first", []string{"pass", "password"}, []string{"password pass"}, "[MASKED] [MASKED]"},
		{"empty secret ignored", []string{""}, []string{"hi"}, "hi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			m := NewMaskWriter(&out, tt.secrets)
			for _, c := range tt.chunks {
				if n, err := m.Write([]byte(c)); err != nil || n != len(c) {
					t.Fatalf("write: %d %v", n, err)
				}
			}
			m.Flush()
			if out.String() != tt.want {
				t.Fatalf("got %q want %q", out.String(), tt.want)
			}
		})
	}
}
