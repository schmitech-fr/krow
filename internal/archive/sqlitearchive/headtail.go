package sqlitearchive

import (
	"bytes"
	"fmt"
	"io"

	"krow/internal/archive"
)

// maxTailBytes is how much of the end of an oversized section is kept, and so the raw output one
// capture may hold in memory. A failure says why in its last lines.
const maxTailBytes = 2 << 20

// maxCutMarker bounds the line written where the middle was dropped, with the newline before it.
const maxCutMarker = 128

// tailPerSection shares the cap: no more than half of it goes to tails, however many containers ran.
func tailPerSection(sections int) int64 {
	return min(maxTailBytes, archive.MaxLogBytesPerExecution/2/int64(max(sections, 1)))
}

// copyHeadTail copies src to dst whole when it fits in head+tail bytes. Otherwise it keeps the first
// head bytes, a line saying how much is missing, and the end of the stream from a line start.
//
// It reads src to its end either way: the tail is only known there. What it holds is the tail alone.
func copyHeadTail(dst io.Writer, src io.Reader, head, tail int64) (written, dropped int64, err error) {
	last := &lastByte{w: dst}
	head = max(head, 0)
	written, err = io.Copy(last, io.LimitReader(src, head))
	if err != nil || written < head {
		return written, 0, err
	}

	ring := &tailRing{size: int(tail)}
	if _, err := io.Copy(ring, src); err != nil {
		return written, 0, err
	}
	end := ring.bytes()
	if ring.total > int64(len(end)) {
		// The window opens mid-line almost always. A stream with no newline in it is kept as it is.
		if i := bytes.IndexByte(end, '\n'); i >= 0 && i < len(end)-1 {
			end = end[i+1:]
		}
		dropped = ring.total - int64(len(end))
		marker := fmt.Sprintf("[krow: %d bytes dropped here, the output is over the archive's cap]\n", dropped)
		if written > 0 && last.b != '\n' {
			marker = "\n" + marker
		}
		n, err := io.WriteString(dst, marker)
		written += int64(n)
		if err != nil {
			return written, dropped, err
		}
	}
	n, err := dst.Write(end)
	return written + int64(n), dropped, err
}

// lastByte remembers the last byte written through it.
type lastByte struct {
	w io.Writer
	b byte
}

func (l *lastByte) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.b = p[n-1]
	}
	return n, err
}

// tailRing keeps the last size bytes written to it. Its buffer is allocated on the first write, so a
// section that fits in its head costs nothing.
type tailRing struct {
	size  int
	buf   []byte
	next  int // where the next byte goes once buf is full: also the oldest byte
	total int64
}

func (t *tailRing) Write(p []byte) (int, error) {
	n := len(p)
	t.total += int64(n)
	if t.buf == nil {
		t.buf = make([]byte, 0, t.size)
	}
	if len(p) > t.size {
		p = p[len(p)-t.size:]
	}
	room := min(t.size-len(t.buf), len(p))
	t.buf = append(t.buf, p[:room]...)
	for p = p[room:]; len(p) > 0; {
		c := copy(t.buf[t.next:], p)
		t.next = (t.next + c) % t.size
		p = p[c:]
	}
	return n, nil
}

// bytes returns what is kept, oldest first.
func (t *tailRing) bytes() []byte {
	if t.next == 0 {
		return t.buf
	}
	return append(append(make([]byte, 0, len(t.buf)), t.buf[t.next:]...), t.buf[:t.next]...)
}
