package runner

import (
	"io"
	"sort"
	"strings"
)

const maskText = "[MASKED]"

// MaskWriter replaces secret values with [MASKED], including values split across Write calls.
// It holds back at most len(longest secret)-1 bytes; call Flush when done.
type MaskWriter struct {
	w       io.Writer
	secrets []string // longest first, no empties
	maxLen  int
	pending []byte
}

func NewMaskWriter(w io.Writer, secrets []string) *MaskWriter {
	m := &MaskWriter{w: w}
	for _, s := range secrets {
		if s != "" {
			m.secrets = append(m.secrets, s)
		}
	}
	sort.Slice(m.secrets, func(i, j int) bool { return len(m.secrets[i]) > len(m.secrets[j]) })
	if len(m.secrets) > 0 {
		m.maxLen = len(m.secrets[0])
	}
	return m
}

func (m *MaskWriter) Write(p []byte) (int, error) {
	if m.maxLen == 0 {
		return m.w.Write(p)
	}
	buf := append(m.pending, p...)
	var out []byte
	i := 0
	for i < len(buf) {
		rest := buf[i:]
		if s := m.match(rest); s != "" {
			out = append(out, maskText...)
			i += len(s)
			continue
		}
		if len(rest) < m.maxLen && m.partial(rest) {
			break // might still become a secret with more data
		}
		out = append(out, buf[i])
		i++
	}
	m.pending = append([]byte(nil), buf[i:]...)
	if len(out) > 0 {
		if _, err := m.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (m *MaskWriter) match(b []byte) string {
	for _, s := range m.secrets {
		if strings.HasPrefix(string(b[:min(len(b), len(s))]), s) {
			return s
		}
	}
	return ""
}

func (m *MaskWriter) partial(b []byte) bool {
	for _, s := range m.secrets {
		if len(b) < len(s) && strings.HasPrefix(s, string(b)) {
			return true
		}
	}
	return false
}

// Flush writes held-back bytes (they can no longer complete a secret).
func (m *MaskWriter) Flush() error {
	if len(m.pending) == 0 {
		return nil
	}
	_, err := m.w.Write(m.pending)
	m.pending = nil
	return err
}
