package benchmarks

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	keySet     = "bench:set"
	keySmall   = "bench:str100"
	keyLarge   = "bench:large16k"
	keyCounter = "bench:counter"
	keyHash    = "bench:hash10"
	keyHMGet   = "bench:user"
	keyTxA     = "bench:tx:a"
	keyTxB     = "bench:tx:b"
)

var (
	valSmall  = strings.Repeat("a", 100)
	valLarge  = strings.Repeat("b", 16<<10)
	keysMGet5 = []string{"bench:m1", "bench:m2", "bench:missing", "bench:m4", "bench:m5"}

	replyOK              = []byte("+OK\r\n")
	replyPong            = []byte("+PONG\r\n")
	replyQueued          = []byte("+QUEUED\r\n")
	replyInt42           = []byte(":42\r\n")
	replyExec2           = []byte("*2\r\n:1\r\n:2\r\n")
	replyClusterDisabled = []byte("-ERR This instance has cluster support disabled\r\n")
	replyBulk100         []byte
	replyBulk16K         []byte

	replyHello2 = []byte(
		"*14\r\n" +
			"$6\r\nserver\r\n$5\r\nredis\r\n" +
			"$7\r\nversion\r\n$5\r\n7.2.0\r\n" +
			"$5\r\nproto\r\n:2\r\n" +
			"$2\r\nid\r\n:1\r\n" +
			"$4\r\nmode\r\n$10\r\nstandalone\r\n" +
			"$4\r\nrole\r\n$6\r\nmaster\r\n" +
			"$7\r\nmodules\r\n*0\r\n",
	)
	replyHello3 = []byte(
		"%7\r\n" +
			"$6\r\nserver\r\n$5\r\nredis\r\n" +
			"$7\r\nversion\r\n$5\r\n7.2.0\r\n" +
			"$5\r\nproto\r\n:3\r\n" +
			"$2\r\nid\r\n:1\r\n" +
			"$4\r\nmode\r\n$10\r\nstandalone\r\n" +
			"$4\r\nrole\r\n$6\r\nmaster\r\n" +
			"$7\r\nmodules\r\n*0\r\n",
	)

	replyMGet5RESP2 = []byte(
		"*5\r\n" +
			"$8\r\nvalue-01\r\n" +
			"$8\r\nvalue-02\r\n" +
			"$-1\r\n" +
			"$8\r\nvalue-04\r\n" +
			"$8\r\nvalue-05\r\n",
	)
	replyMGet5RESP3 = []byte(
		"*5\r\n" +
			"$8\r\nvalue-01\r\n" +
			"$8\r\nvalue-02\r\n" +
			"_\r\n" +
			"$8\r\nvalue-04\r\n" +
			"$8\r\nvalue-05\r\n",
	)

	replyHGetAll10RESP2 []byte
	replyHGetAll10RESP3 []byte

	replyHMGet4 = []byte(
		"*4\r\n" +
			"$5\r\nalice\r\n" +
			"$2\r\n30\r\n" +
			"$4\r\n98.5\r\n" +
			"$1\r\n1\r\n",
	)
)

func init() {
	replyBulk100 = fmt.Appendf(nil, "$%d\r\n%s\r\n", len(valSmall), valSmall)
	replyBulk16K = fmt.Appendf(nil, "$%d\r\n%s\r\n", len(valLarge), valLarge)

	var body strings.Builder
	for i := range 10 {
		f := fmt.Sprintf("field_%02d", i)
		v := fmt.Sprintf("value_%02d_payload", i)
		fmt.Fprintf(&body, "$%d\r\n%s\r\n$%d\r\n%s\r\n", len(f), f, len(v), v)
	}
	replyHGetAll10RESP2 = []byte("*20\r\n" + body.String())
	replyHGetAll10RESP3 = []byte("%10\r\n" + body.String())
}

// connCounters tracks per-connection Read and Write calls on separate cache
// lines so concurrent reader and writer goroutines (e.g., rueidis) never
// false-share and pooled connections never contend across goroutines.
type connCounters struct {
	reads  atomic.Int64
	_      [56]byte
	writes atomic.Int64
	_      [56]byte
}

// ioTracker aggregates per-connection Read/Write counts for b.ReportMetric.
type ioTracker struct {
	mu    sync.Mutex
	conns []*connCounters
}

func (t *ioTracker) newCounters() *connCounters {
	cnt := &connCounters{}
	t.mu.Lock()
	t.conns = append(t.conns, cnt)
	t.mu.Unlock()
	return cnt
}

func (t *ioTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	for _, c := range t.conns {
		c.reads.Store(0)
		c.writes.Store(0)
	}
	t.mu.Unlock()
}

func (t *ioTracker) totals() (reads, writes int64) {
	if t == nil {
		return 0, 0
	}
	t.mu.Lock()
	for _, c := range t.conns {
		reads += c.reads.Load()
		writes += c.writes.Load()
	}
	t.mu.Unlock()
	return reads, writes
}

func (t *ioTracker) report(b *testing.B) {
	if t == nil || b.N <= 0 {
		return
	}
	r, w := t.totals()
	b.ReportMetric(float64(r)/float64(b.N), "reads/op")
	b.ReportMetric(float64(w)/float64(b.N), "writes/op")
}

// countingConn wraps a real net.Conn to record Read/Write call counts with
// zero per-call heap allocations.
type countingConn struct {
	net.Conn
	cnt *connCounters
}

func (c *countingConn) Read(p []byte) (int, error) {
	c.cnt.reads.Add(1)
	return c.Conn.Read(p)
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.cnt.writes.Add(1)
	return c.Conn.Write(p)
}

const (
	parseArray = iota
	parseArrayNum
	parseBulk
	parseBulkNum
	parseBody
	parseBodyCRLF
	parseInline
)

// respParser is a zero-allocation streaming RESP2/RESP3 request parser shared
// by mockConn and mockTCPServer.
type respParser struct {
	state    int
	num      int
	remArgs  int
	argIdx   int
	remBytes int
	skipCRLF int
	cmdBuf   [16]byte
	cmdLen   int
	arg1Buf  [32]byte
	arg1Len  int
	inMulti  bool
	resp3    bool
}

func eqASCII(buf []byte, upper string) bool {
	if len(buf) != len(upper) {
		return false
	}
	for i := range buf {
		ch := buf[i]
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		if ch != upper[i] {
			return false
		}
	}
	return true
}

func (rp *respParser) selectReply() []byte {
	cmd := rp.cmdBuf[:rp.cmdLen]
	arg1 := rp.arg1Buf[:rp.arg1Len]

	if rp.inMulti {
		if eqASCII(cmd, "EXEC") {
			rp.inMulti = false
			return replyExec2
		}
		if eqASCII(cmd, "DISCARD") {
			rp.inMulti = false
			return replyOK
		}
		return replyQueued
	}

	switch {
	case eqASCII(cmd, "SET"):
		return replyOK
	case eqASCII(cmd, "GET"):
		if string(arg1) == keyLarge {
			return replyBulk16K
		}
		return replyBulk100
	case eqASCII(cmd, "INCR"), eqASCII(cmd, "INCRBY"):
		return replyInt42
	case eqASCII(cmd, "MGET"):
		if rp.resp3 {
			return replyMGet5RESP3
		}
		return replyMGet5RESP2
	case eqASCII(cmd, "HGETALL"):
		if rp.resp3 {
			return replyHGetAll10RESP3
		}
		return replyHGetAll10RESP2
	case eqASCII(cmd, "HMGET"):
		return replyHMGet4
	case eqASCII(cmd, "MULTI"):
		rp.inMulti = true
		return replyOK
	case eqASCII(cmd, "PING"):
		return replyPong
	case eqASCII(cmd, "HELLO"):
		if len(arg1) == 1 && arg1[0] == '3' {
			rp.resp3 = true
			return replyHello3
		}
		rp.resp3 = false
		return replyHello2
	case eqASCII(cmd, "CLUSTER"):
		return replyClusterDisabled
	case eqASCII(cmd, "CLIENT"), eqASCII(cmd, "AUTH"), eqASCII(cmd, "SELECT"), eqASCII(cmd, "DEL"), eqASCII(cmd, "WATCH"), eqASCII(cmd, "UNWATCH"):
		return replyOK
	default:
		return replyOK
	}
}

// feed parses bytes from p until p is exhausted or dst is full, returning the
// number of bytes consumed and the number of replies written into dst.
func (rp *respParser) feed(p []byte, dst [][]byte) (consumed, count int) {
	i := 0
	n := len(p)
	for i < n && count < len(dst) {
		switch rp.state {
		case parseArray:
			if p[i] == '*' {
				rp.num = 0
				rp.state = parseArrayNum
				i++
			} else {
				rp.cmdLen = 0
				rp.arg1Len = 0
				rp.state = parseInline
			}

		case parseArrayNum:
			b := p[i]
			i++
			if b >= '0' && b <= '9' {
				rp.num = rp.num*10 + int(b-'0')
			} else if b == '\n' {
				rp.remArgs = rp.num
				rp.argIdx = 0
				rp.cmdLen = 0
				rp.arg1Len = 0
				if rp.remArgs == 0 {
					dst[count] = replyOK
					count++
					rp.state = parseArray
				} else {
					rp.state = parseBulk
				}
			}

		case parseBulk:
			if p[i] == '$' {
				rp.num = 0
				rp.state = parseBulkNum
			}
			i++

		case parseBulkNum:
			b := p[i]
			i++
			if b >= '0' && b <= '9' {
				rp.num = rp.num*10 + int(b-'0')
			} else if b == '\n' {
				rp.remBytes = rp.num
				rp.state = parseBody
			}

		case parseBody:
			take := min(rp.remBytes, n-i)
			if rp.argIdx == 0 && rp.cmdLen < len(rp.cmdBuf) {
				cp := copy(rp.cmdBuf[rp.cmdLen:], p[i:i+take])
				rp.cmdLen += cp
			} else if rp.argIdx == 1 && rp.arg1Len < len(rp.arg1Buf) {
				cp := copy(rp.arg1Buf[rp.arg1Len:], p[i:i+take])
				rp.arg1Len += cp
			}
			i += take
			rp.remBytes -= take
			if rp.remBytes == 0 {
				rp.skipCRLF = 2
				rp.state = parseBodyCRLF
			}

		case parseBodyCRLF:
			skip := min(rp.skipCRLF, n-i)
			i += skip
			rp.skipCRLF -= skip
			if rp.skipCRLF == 0 {
				rp.argIdx++
				rp.remArgs--
				if rp.remArgs == 0 {
					dst[count] = rp.selectReply()
					count++
					rp.state = parseArray
				} else {
					rp.state = parseBulk
				}
			}

		case parseInline:
			b := p[i]
			i++
			if b == '\n' {
				dst[count] = rp.selectReply()
				count++
				rp.state = parseArray
			} else if b != '\r' && rp.cmdLen < len(rp.cmdBuf) {
				rp.cmdBuf[rp.cmdLen] = b
				rp.cmdLen++
			}
		}
	}
	return i, count
}

// mockConn is a zero-allocation, full-duplex in-memory RESP2/RESP3 net.Conn.
// Request parsing in Write and immutable reply copying in Read execute outside
// c.mu so concurrent reader and writer goroutines (e.g., rueidis) never block
// each other on parsing or payload copies.
type mockConn struct {
	mu       sync.Mutex
	cond     *sync.Cond
	queue    [][]byte
	head     int
	tail     int
	count    int
	off      int
	waiting  bool
	closed   atomic.Bool
	timedOut atomic.Bool

	// Exclusive to Write (single writer per net.Conn).
	parser respParser

	cnt *connCounters
}

func newMockConn(cnt *connCounters) *mockConn {
	c := &mockConn{
		queue: make([][]byte, 256),
		cnt:   cnt,
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *mockConn) enqueueLocked(reply []byte) {
	if c.count == len(c.queue) {
		nq := make([][]byte, len(c.queue)*2)
		n := copy(nq, c.queue[c.head:])
		copy(nq[n:], c.queue[:c.head])
		c.queue = nq
		c.head = 0
		c.tail = c.count
	}
	c.queue[c.tail] = reply
	c.tail = (c.tail + 1) & (len(c.queue) - 1)
	c.count++
}

func (c *mockConn) Write(p []byte) (int, error) {
	if c.cnt != nil {
		c.cnt.writes.Add(1)
	}
	if c.closed.Load() {
		return 0, net.ErrClosed
	}

	var batch [64][]byte
	rem := p
	for len(rem) > 0 {
		consumed, k := c.parser.feed(rem, batch[:])
		rem = rem[consumed:]
		if k == 0 {
			continue
		}
		c.mu.Lock()
		if c.closed.Load() {
			c.mu.Unlock()
			return 0, net.ErrClosed
		}
		for i := range k {
			c.enqueueLocked(batch[i])
		}
		needSignal := c.waiting
		c.mu.Unlock()
		if needSignal {
			c.cond.Signal()
		}
	}
	return len(p), nil
}

func (c *mockConn) Read(b []byte) (int, error) {
	if c.cnt != nil {
		c.cnt.reads.Add(1)
	}
	var segs [32][]byte
	segCount := 0
	rem := len(b)

	c.mu.Lock()
	for c.count == 0 {
		if c.closed.Load() {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if c.timedOut.Load() {
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		c.waiting = true
		c.cond.Wait()
		c.waiting = false
	}

	for c.count > 0 && rem > 0 && segCount < len(segs) {
		cur := c.queue[c.head]
		avail := cur[c.off:]
		if len(avail) > rem {
			segs[segCount] = avail[:rem]
			c.off += rem
			rem = 0
			segCount++
			break
		}
		segs[segCount] = avail
		rem -= len(avail)
		segCount++
		c.queue[c.head] = nil
		c.head = (c.head + 1) & (len(c.queue) - 1)
		c.count--
		c.off = 0
	}
	c.mu.Unlock()

	copied := 0
	for i := range segCount {
		copied += copy(b[copied:], segs[i])
	}
	return copied, nil
}

func (c *mockConn) Close() error {
	c.mu.Lock()
	c.closed.Store(true)
	c.cond.Broadcast()
	c.mu.Unlock()
	return nil
}

var (
	mockLocalAddr  = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
	mockRemoteAddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 6379}
)

func (c *mockConn) LocalAddr() net.Addr  { return mockLocalAddr }
func (c *mockConn) RemoteAddr() net.Addr { return mockRemoteAddr }
func (c *mockConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}
func (c *mockConn) SetReadDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		c.mu.Lock()
		c.timedOut.Store(true)
		c.cond.Broadcast()
		c.mu.Unlock()
	} else if c.timedOut.Load() {
		c.mu.Lock()
		c.timedOut.Store(false)
		c.mu.Unlock()
	}
	return nil
}
func (c *mockConn) SetWriteDeadline(time.Time) error { return nil }

// mockTCPServer serves the same RESP2/RESP3 mock protocol over real loopback
// TCP sockets (127.0.0.1:0) when MOCK_TCP=1, capturing real kernel read/write
// syscalls and socket buffering without requiring an external Redis server.
type mockTCPServer struct {
	ln     net.Listener
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

func startMockTCPServer() (*mockTCPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &mockTCPServer{
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *mockTCPServer) addr() string {
	return s.ln.Addr().String()
}

func (s *mockTCPServer) acceptLoop() {
	defer s.wg.Done()
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			nc.Close()
			return
		}
		s.conns[nc] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serveConn(nc)
	}
}

func (s *mockTCPServer) serveConn(nc net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, nc)
		s.mu.Unlock()
		nc.Close()
		s.wg.Done()
	}()
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	var p respParser
	rbuf := make([]byte, 64<<10)
	bw := bufio.NewWriterSize(nc, 64<<10)
	var batch [64][]byte
	for {
		n, err := nc.Read(rbuf)
		if n > 0 {
			chunk := rbuf[:n]
			for len(chunk) > 0 {
				consumed, k := p.feed(chunk, batch[:])
				chunk = chunk[consumed:]
				for i := range k {
					if _, werr := bw.Write(batch[i]); werr != nil {
						return
					}
				}
			}
			if bw.Buffered() > 0 {
				if werr := bw.Flush(); werr != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *mockTCPServer) close() {
	s.mu.Lock()
	s.closed = true
	_ = s.ln.Close()
	for nc := range s.conns {
		_ = nc.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
