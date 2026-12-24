package platform

import (
	"cmp"
	"strings"
	"sync"
)

// Tail keeps the end of what is written to it, the last Limit bytes or 2 KB,
// such as what a command said last.
type Tail struct {
	Limit int
	mu    sync.Mutex
	buf   []byte
	cut   bool
}

func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	// Waiting for twice the limit keeps a chatty command's writes cheap.
	if limit := t.limit(); len(t.buf) > 2*limit {
		t.buf, t.cut = append(t.buf[:0], t.buf[len(t.buf)-limit:]...), true
	}
	return len(p), nil
}

func (t *Tail) limit() int { return cmp.Or(t.Limit, 2<<10) }

// Text is the kept end, and whether anything before it was dropped.
func (t *Tail) Text() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	start := max(0, len(t.buf)-t.limit())
	return strings.ToValidUTF8(string(t.buf[start:]), "�"), t.cut || start > 0
}

// LastLine is the last non-empty line written, trimmed.
func (t *Tail) LastLine() string {
	text, _ := t.Text()
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
