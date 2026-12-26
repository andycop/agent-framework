package box

import (
	"fmt"
	"strings"
	"sync"
)

// output keeps the start and the end of what is written to it.
type output struct {
	mu   sync.Mutex
	half int
	head []byte
	tail []byte // a ring once it is full
	at   int    // where the ring's oldest byte is
	n    int64
	shut bool // what comes now is counted by nobody
}

func newOutput(keep int) *output { return &output{half: keep / 2} }

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	size := len(p)
	if o.shut {
		return size, nil
	}
	o.n += int64(size)
	if room := o.half - len(o.head); room > 0 {
		k := min(room, len(p))
		o.head, p = append(o.head, p[:k]...), p[k:]
	}
	if len(p) > o.half {
		p = p[len(p)-o.half:]
	}
	if room := o.half - len(o.tail); room > 0 {
		k := min(room, len(p))
		o.tail, p = append(o.tail, p[:k]...), p[k:]
	}
	for len(p) > 0 {
		k := copy(o.tail[o.at:], p)
		o.at, p = (o.at+k)%o.half, p[k:]
	}
	return size, nil
}

// take returns what was kept, with a line where some was left out, and stops
// keeping more.
func (o *output) take() (text string, n, cut int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.shut = true
	tail := string(o.tail[o.at:]) + string(o.tail[:o.at])
	text, cut = string(o.head), o.n-int64(len(o.head)+len(tail))
	if cut > 0 {
		text += fmt.Sprintf("\n[%d bytes of output left out here]\n", cut)
	}
	// Bytes that are no text, a character cut in two among them, are shown as
	// such; NUL is not storable everywhere.
	text = strings.ReplaceAll(strings.ToValidUTF8(text+tail, "\uFFFD"), "\x00", "\uFFFD")
	return text, o.n, cut
}
