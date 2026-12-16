package redistest

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type memAddr struct{}

func (memAddr) Network() string { return "tcp" }
func (memAddr) String() string  { return "127.0.0.1:6379" }

// pipeDeadline implements net.Conn read/write deadline semantics in memory.
type pipeDeadline struct {
	mu     sync.Mutex
	gen    uint64
	timer  *time.Timer
	cancel chan struct{}
	closed bool
}

func makePipeDeadline() pipeDeadline {
	return pipeDeadline{cancel: make(chan struct{})}
}

func (d *pipeDeadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}

	if t.IsZero() {
		if d.closed {
			d.cancel = make(chan struct{})
			d.closed = false
		}
		return
	}
	if dur := time.Until(t); dur > 0 {
		if d.closed {
			d.cancel = make(chan struct{})
			d.closed = false
		}
		gen, ch := d.gen, d.cancel
		d.timer = time.AfterFunc(dur, func() {
			d.mu.Lock()
			if d.gen == gen && d.cancel == ch && !d.closed {
				d.closed = true
				close(ch)
			}
			d.mu.Unlock()
		})
		return
	}
	if !d.closed {
		d.closed = true
		close(d.cancel)
	}
}

func (d *pipeDeadline) wait() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel
}

func (d *pipeDeadline) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

func isClosedChan(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// pipeBuf is an unbounded in-memory byte queue so pipelined writes never
// deadlock against server replies.
type pipeBuf struct {
	mu     sync.Mutex
	buf    []byte
	closed bool
	ready  chan struct{}
}

func newPipeBuf() *pipeBuf {
	return &pipeBuf{ready: make(chan struct{})}
}

func (b *pipeBuf) read(p []byte, dl *pipeDeadline, localClosed *atomic.Bool) (int, error) {
	for {
		if localClosed.Load() {
			return 0, net.ErrClosed
		}
		if isClosedChan(dl.wait()) {
			return 0, os.ErrDeadlineExceeded
		}
		b.mu.Lock()
		if localClosed.Load() {
			b.mu.Unlock()
			return 0, net.ErrClosed
		}
		if len(b.buf) > 0 {
			n := copy(p, b.buf)
			b.buf = b.buf[n:]
			if len(b.buf) == 0 {
				b.buf = b.buf[:0]
			} else if cap(b.buf) > 4096 && len(b.buf) <= cap(b.buf)/2 {
				compacted := make([]byte, len(b.buf))
				copy(compacted, b.buf)
				b.buf = compacted
			}
			b.mu.Unlock()
			return n, nil
		}
		if b.closed {
			b.mu.Unlock()
			return 0, io.EOF
		}
		ready := b.ready
		b.mu.Unlock()

		select {
		case <-dl.wait():
			if localClosed.Load() {
				return 0, net.ErrClosed
			}
			return 0, os.ErrDeadlineExceeded
		case <-ready:
		}
	}
}

func (b *pipeBuf) write(p []byte, dl *pipeDeadline, localClosed *atomic.Bool) (int, error) {
	if localClosed.Load() {
		return 0, net.ErrClosed
	}
	if isClosedChan(dl.wait()) {
		return 0, os.ErrDeadlineExceeded
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if localClosed.Load() || b.closed {
		return 0, net.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	b.buf = append(b.buf, p...)
	close(b.ready)
	b.ready = make(chan struct{})
	return len(p), nil
}

func (b *pipeBuf) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.ready)
	}
	b.mu.Unlock()
}

// memConn is one end of a full-duplex buffered in-memory net.Conn pair.
type memConn struct {
	r, w        *pipeBuf
	rdl         pipeDeadline
	wdl         pipeDeadline
	localClosed atomic.Bool
	once        sync.Once
	other       *memConn
}

func newMemConnPair() (*memConn, *memConn) {
	c2s := newPipeBuf()
	s2c := newPipeBuf()
	client := &memConn{r: s2c, w: c2s, rdl: makePipeDeadline(), wdl: makePipeDeadline()}
	server := &memConn{r: c2s, w: s2c, rdl: makePipeDeadline(), wdl: makePipeDeadline()}
	client.other = server
	server.other = client
	return client, server
}

func (c *memConn) Read(p []byte) (int, error)  { return c.r.read(p, &c.rdl, &c.localClosed) }
func (c *memConn) Write(p []byte) (int, error) { return c.w.write(p, &c.wdl, &c.localClosed) }

func (c *memConn) Close() error {
	c.once.Do(func() {
		c.localClosed.Store(true)
		c.r.close()
		c.w.close()
		c.rdl.stop()
		c.wdl.stop()
	})
	return nil
}

func (c *memConn) LocalAddr() net.Addr  { return memAddr{} }
func (c *memConn) RemoteAddr() net.Addr { return memAddr{} }

func (c *memConn) SetDeadline(t time.Time) error {
	c.rdl.set(t)
	c.wdl.set(t)
	return nil
}

func (c *memConn) SetReadDeadline(t time.Time) error {
	c.rdl.set(t)
	return nil
}

func (c *memConn) SetWriteDeadline(t time.Time) error {
	c.wdl.set(t)
	return nil
}
