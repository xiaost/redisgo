package benchmarks

import (
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

const (
	parseArray = iota
	parseArrayNum
	parseBulk
	parseBulkNum
	parseBody
	parseBodyCRLF
	parseInline
)

// mockConn is a zero-allocation in-memory RESP2/RESP3 net.Conn.
// It parses incoming RESP commands strictly 1-to-1 and enqueues pre-encoded
// reply slices, supporting both synchronous pooled clients (redisgo, redigo,
// go-redis) and concurrent reader/writer multiplexed clients (rueidis).
type mockConn struct {
	mu       sync.Mutex
	cond     *sync.Cond
	queue    [][]byte
	head     int
	tail     int
	count    int
	off      int
	waiting  bool
	closed   bool
	timedOut atomic.Bool

	// RESP streaming parser state (accessed only inside Write).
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

func newMockConn() *mockConn {
	c := &mockConn{
		queue: make([][]byte, 256),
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

func (c *mockConn) selectReply() []byte {
	cmd := c.cmdBuf[:c.cmdLen]
	arg1 := c.arg1Buf[:c.arg1Len]

	if c.inMulti {
		if eqASCII(cmd, "EXEC") {
			c.inMulti = false
			return replyExec2
		}
		if eqASCII(cmd, "DISCARD") {
			c.inMulti = false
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
		if c.resp3 {
			return replyMGet5RESP3
		}
		return replyMGet5RESP2
	case eqASCII(cmd, "HGETALL"):
		if c.resp3 {
			return replyHGetAll10RESP3
		}
		return replyHGetAll10RESP2
	case eqASCII(cmd, "HMGET"):
		return replyHMGet4
	case eqASCII(cmd, "MULTI"):
		c.inMulti = true
		return replyOK
	case eqASCII(cmd, "PING"):
		return replyPong
	case eqASCII(cmd, "HELLO"):
		if len(arg1) == 1 && arg1[0] == '3' {
			c.resp3 = true
			return replyHello3
		}
		c.resp3 = false
		return replyHello2
	case eqASCII(cmd, "CLUSTER"):
		return replyClusterDisabled
	case eqASCII(cmd, "CLIENT"), eqASCII(cmd, "AUTH"), eqASCII(cmd, "SELECT"), eqASCII(cmd, "DEL"), eqASCII(cmd, "WATCH"), eqASCII(cmd, "UNWATCH"):
		return replyOK
	default:
		return replyOK
	}
}

func (c *mockConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}

	i := 0
	n := len(p)
	for i < n {
		switch c.state {
		case parseArray:
			if p[i] == '*' {
				c.num = 0
				c.state = parseArrayNum
				i++
			} else {
				c.cmdLen = 0
				c.arg1Len = 0
				c.state = parseInline
			}

		case parseArrayNum:
			b := p[i]
			i++
			if b >= '0' && b <= '9' {
				c.num = c.num*10 + int(b-'0')
			} else if b == '\n' {
				c.remArgs = c.num
				c.argIdx = 0
				c.cmdLen = 0
				c.arg1Len = 0
				if c.remArgs == 0 {
					c.enqueueLocked(replyOK)
					c.state = parseArray
				} else {
					c.state = parseBulk
				}
			}

		case parseBulk:
			if p[i] == '$' {
				c.num = 0
				c.state = parseBulkNum
			}
			i++

		case parseBulkNum:
			b := p[i]
			i++
			if b >= '0' && b <= '9' {
				c.num = c.num*10 + int(b-'0')
			} else if b == '\n' {
				c.remBytes = c.num
				c.state = parseBody
			}

		case parseBody:
			take := min(c.remBytes, n-i)
			if c.argIdx == 0 && c.cmdLen < len(c.cmdBuf) {
				cp := copy(c.cmdBuf[c.cmdLen:], p[i:i+take])
				c.cmdLen += cp
			} else if c.argIdx == 1 && c.arg1Len < len(c.arg1Buf) {
				cp := copy(c.arg1Buf[c.arg1Len:], p[i:i+take])
				c.arg1Len += cp
			}
			i += take
			c.remBytes -= take
			if c.remBytes == 0 {
				c.skipCRLF = 2
				c.state = parseBodyCRLF
			}

		case parseBodyCRLF:
			skip := min(c.skipCRLF, n-i)
			i += skip
			c.skipCRLF -= skip
			if c.skipCRLF == 0 {
				c.argIdx++
				c.remArgs--
				if c.remArgs == 0 {
					c.enqueueLocked(c.selectReply())
					c.state = parseArray
				} else {
					c.state = parseBulk
				}
			}

		case parseInline:
			b := p[i]
			i++
			if b == '\n' {
				c.enqueueLocked(c.selectReply())
				c.state = parseArray
			} else if b != '\r' && c.cmdLen < len(c.cmdBuf) {
				c.cmdBuf[c.cmdLen] = b
				c.cmdLen++
			}
		}
	}

	if c.waiting && c.count > 0 {
		c.cond.Signal()
	}
	c.mu.Unlock()
	return n, nil
}

func (c *mockConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	for c.count == 0 {
		if c.closed {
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

	copied := 0
	for c.count > 0 && copied < len(b) {
		cur := c.queue[c.head]
		n := copy(b[copied:], cur[c.off:])
		copied += n
		c.off += n
		if c.off == len(cur) {
			c.queue[c.head] = nil
			c.head = (c.head + 1) & (len(c.queue) - 1)
			c.count--
			c.off = 0
		}
	}
	c.mu.Unlock()
	return copied, nil
}

func (c *mockConn) Close() error {
	c.mu.Lock()
	c.closed = true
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
