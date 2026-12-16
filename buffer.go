package redisgo

import (
	"bytes"
	"io"
	"sync/atomic"
	"time"
)

const (
	minReadBufferSize = 100
	// maxEmptyReads bounds consecutive (0, nil) reads before giving up,
	// like bufio does, so a misbehaving io.Reader cannot spin the reader.
	maxEmptyReads = 100
	// maxReuseBuf bounds the size of a buffer reused by reclaim, so a
	// buffer grown for one large reply is not kept by the conn. It fits a
	// 64KB value with its CRLF and the room readmore leaves for a header.
	maxReuseBuf = 64<<10 + 2 + minReadBufferSize
)

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// reader is a buffered reader tailored for scoped RESP decoding.
// Slices handed out during a single reply remain valid until reclaim is called
// before the next reply: when the buffer runs out of room mid-reply, grow
// allocates a new buffer so earlier elements of the in-flight array reply are
// never overwritten. Between replies, reclaim reuses the buffer from offset 0.
type reader struct {
	rd   io.Reader
	b    []byte
	r    int
	w    int
	sz   int
	safe int // >= 0: no in-flight slice references b[:safe]; < 0: standalone (never compact)

	// A read deadline of now+timeout, or limit if earlier, is set before
	// the first read from rd after disarm, so replies already buffered cost
	// no deadline update. The Conn arms its write deadline the same way.
	dl         readDeadliner
	timeout    time.Duration
	await      bool      // awaiting first byte of a blocking reply; skips timeout
	limit      time.Time // see Conn.setLimit
	hasLimit   bool
	armed      bool
	dlset      bool        // a read deadline is set on dl
	byLimit    bool        // the last deadline set, read or write, is limit
	watchLimit bool        // Receive can interrupt this read when its context ends
	broken     atomic.Bool // the net.Conn was closed to interrupt a read, for want of read deadlines
	canceled   atomic.Bool
}

func (r *reader) init(rd io.Reader, sz int) {
	if sz < minReadBufferSize {
		sz = minReadBufferSize
	}
	r.rd = rd
	r.dl, _ = rd.(readDeadliner)
	r.b = make([]byte, sz)
	r.sz = sz
	r.safe = -1
}

// oversized reports whether reading a bulk string of n bytes through the
// buffer would grow it past what reclaim reuses, see readmore, so that the
// buffer would be allocated for this reply only.
func (r *reader) oversized(n int) bool {
	return n+2+minReadBufferSize > max(r.sz, maxReuseBuf)
}

// resize changes the buffer size between replies, keeping buffered data.
func (r *reader) resize(sz int) {
	if sz < minReadBufferSize {
		sz = minReadBufferSize
	}
	if sz == r.sz {
		return
	}
	b := r.bytes()
	r.sz = sz
	r.b = make([]byte, max(sz, len(b)))
	r.r = 0
	r.w = copy(r.b, b)
	if r.safe >= 0 {
		r.safe = 0
	}
}

func newReader(r io.Reader, sz int) *reader {
	var br reader
	br.init(r, sz)
	return &br
}

// disarm makes the next read from rd set a new read deadline.
func (r *reader) disarm() {
	r.armed = false
}

// drop lets go of a drained buffer larger than reclaim reuses, so the conn
// does not keep the memory of one large reply until its next read.
func (r *reader) drop() {
	if r.r == r.w && len(r.b) > max(r.sz, maxReuseBuf) {
		r.b, r.r, r.w = nil, 0, 0
		if r.safe >= 0 {
			r.safe = 0
		}
	}
}

// reclaim makes consumed buffer space reusable before reading the next reply.
// When unread pipelined bytes remain and the tail is nearly full, it shifts
// them down to 0 once enough dead space has accumulated to amortize the copy.
func (r *reader) reclaim() {
	if r.r == r.w {
		if len(r.b) <= max(r.sz, maxReuseBuf) {
			r.r, r.w = 0, 0
		}
	} else if r.r > 0 {
		r.reclaimShift()
	}
	r.safe = r.r
}

func (r *reader) reclaimShift() {
	if len(r.b) <= max(r.sz, maxReuseBuf) && len(r.b)-r.w < minReadBufferSize && r.r >= r.w-r.r {
		n := copy(r.b, r.b[r.r:r.w])
		r.r = 0
		r.w = n
	}
}

// compact shifts unread bytes down to 0 when nothing in the current reply
// references b[:r] and doing so provides at least need free bytes in a
// reusable buffer.
func (r *reader) compact(need int) bool {
	if r.safe < 0 || r.r != r.safe || r.r <= 0 {
		return false
	}
	if len(r.b) > max(r.sz, maxReuseBuf) {
		return false
	}
	if len(r.b)-r.buffered() < need {
		return false
	}
	n := copy(r.b, r.b[r.r:r.w])
	r.r = 0
	r.w = n
	r.safe = 0
	return true
}

func (r *reader) buffered() int {
	return r.w - r.r
}

func (r *reader) free() int {
	return len(r.b) - r.w
}

func (r *reader) bytes() []byte {
	return r.b[r.r:r.w]
}

func (r *reader) buf() []byte {
	return r.b[r.w:]
}

// grow replaces the buffer with a new one of at least sz bytes holding the
// buffered data. The old buffer stays intact for slices handed out during the
// current in-flight reply.
func (r *reader) grow(sz int) {
	if limit := max(r.sz, maxReuseBuf); r.safe >= 0 && r.r > r.safe && len(r.b) <= limit {
		// Mid-reply growth (e.g. a multi-bulk array larger than r.b): grow
		// geometrically up to the reuse limit so subsequent replies of the same
		// size fit in one buffer and read.
		cap2 := limit
		if len(r.b) < limit/2 {
			cap2 = 2 * len(r.b)
		}
		if sz < cap2 {
			sz = cap2
		}
	}
	if sz < r.sz {
		sz = r.sz
	}
	b := r.bytes()
	r.b = make([]byte, sz)
	r.r = 0
	r.w = copy(r.b, b)
	if r.safe >= 0 {
		r.safe = 0
	}
}

// read reads from rd into the free space of the buffer, setting the read
// deadline first if needed.
func (r *reader) read() (int, error) {
	if !r.armed && (r.timeout > 0 || r.hasLimit || r.dlset) && r.dl != nil {
		if err := r.arm(); err != nil {
			return 0, err
		}
	}
	return r.rd.Read(r.buf())
}

// arm sets the read deadline of the current reply, or lifts the one of an
// earlier reply if no deadline applies.
func (r *reader) arm() error {
	r.armed = true
	timeout := r.timeout
	if r.await {
		timeout = 0
	}
	t := r.deadline(timeout)
	if err := r.dl.SetReadDeadline(t); err != nil {
		if r.watchLimit && r.byLimit && !r.dlset {
			return nil
		}
		return err
	}
	r.dlset = !t.IsZero()
	if r.canceled.Load() {
		// Context cancellation raced before SetReadDeadline; restore the past
		// deadline so the subsequent Read unblocks immediately.
		_ = r.dl.SetReadDeadline(time.Unix(1, 0))
		r.dlset = true
	}
	return nil
}

// deadline returns the deadline of an I/O starting now: now+timeout if
// timeout is positive, or limit if set and earlier. The zero time means
// no deadline. It records whether limit is the deadline in byLimit.
func (r *reader) deadline(timeout time.Duration) time.Time {
	var t time.Time
	if timeout > 0 {
		t = time.Now().Add(timeout)
	}
	r.byLimit = r.hasLimit && (t.IsZero() || r.limit.Before(t))
	if r.byLimit {
		t = r.limit
	}
	return t
}

// readmore reads at least n more bytes into the buffer.
func (r *reader) readmore(n int) error {
	if r.free() < n && !r.compact(n) {
		// leave room for the header of a reply of the same size, so a
		// reused buffer fits it
		r.grow(r.buffered() + n + minReadBufferSize)
	}
	empty := 0
	for n > 0 {
		readn, err := r.read()
		r.w += readn
		n -= readn
		if err != nil {
			if err == io.EOF && n <= 0 {
				return nil
			}
			return err
		}
		if readn > 0 {
			empty = 0
			continue
		}
		if empty++; empty >= maxEmptyReads {
			return io.ErrNoProgress
		}
	}
	return nil
}

// readFull reads exactly len(dst) bytes directly from rd into dst,
// arming the read deadline on the first read if needed.
func (r *reader) readFull(dst []byte) error {
	empty := 0
	for len(dst) > 0 {
		if !r.armed && (r.timeout > 0 || r.hasLimit || r.dlset) && r.dl != nil {
			if err := r.arm(); err != nil {
				return err
			}
		}
		n, err := r.rd.Read(dst)
		dst = dst[n:]
		if err != nil {
			if err == io.EOF && len(dst) == 0 {
				return nil
			}
			return err
		}
		if n > 0 {
			empty = 0
			continue
		}
		if empty++; empty >= maxEmptyReads {
			return io.ErrNoProgress
		}
	}
	return nil
}

// Read reads n bytes from underlying reader.
func (r *reader) Read(n int) (b []byte, err error) {
	if bn := r.buffered(); bn < n {
		if err = r.readmore(n - bn); err != nil {
			return
		}
	}
	b = r.bytes()[:n:n]
	r.r += n
	return
}

// fillmore reads whatever is available into the buffer, growing it
// geometrically when it is nearly full.
func (r *reader) fillmore() error {
	if r.free() < minReadBufferSize && !r.compact(minReadBufferSize) {
		r.grow(2 * r.buffered())
	}
	for empty := 0; ; empty++ {
		readn, err := r.read()
		if readn > 0 {
			r.w += readn
			if err == io.EOF {
				err = nil
			}
			return err
		}
		if err != nil {
			return err
		}
		if empty >= maxEmptyReads {
			return io.ErrNoProgress
		}
	}
}

// maxLine bounds a line of RESP, a status, an error, an integer, or the
// header of a bulk string or an array, before its CRLF: a peer that sends a
// longer one, or never ends it, does not grow the buffer without end. It is
// maxLen, as a script may return a status or an error of any length; a
// variable, which tests lower.
var maxLine = maxLen

// Readline reads a line ending with CRLF, of at most maxLine bytes before it,
// or fails with ErrProtocol.
func (r *reader) Readline() (b []byte, err error) {
	if r.buffered() == 0 {
		err = r.fillmore()
	}
	start := 0
	for err == nil {
		p := r.bytes()
		pos := bytes.IndexByte(p[start:], lf)
		if pos > 0 && p[start+pos-1] == cr {
			if start+pos-1 > maxLine {
				return nil, ErrProtocol
			}
			b = p[: start+pos+1 : start+pos+1]
			r.r += (start + pos + 1)
			return
		}
		if pos >= 0 {
			start += pos + 1
			continue
		}
		if len(p) > maxLine+1 { // no CRLF ends it within maxLine
			return nil, ErrProtocol
		}
		start = max(start, len(p)-1) // scanned, but for a CR that the next byte may end
		err = r.fillmore()
	}
	return
}
