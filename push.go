package redisgo

type pushState struct {
	cmd                       string
	left                      int
	channels, patterns, shard int64
	monitor                   bool
}

var (
	errPushPending      = &detailError{base: ErrPending, detail: "read the complete reply with RecvReply before sending another command in push mode"}
	errMonitorActive    = &detailError{base: ErrPushMode, detail: "MONITOR is a dedicated stream: use RecvReply to read it or Close to leave it"}
	errShardUnsubscribe = &detailError{base: ErrPushMode, detail: "cannot send SUNSUBSCRIBE with active shard subscriptions: Redis Cluster sends identical notifications on slot moves; SSUBSCRIBE to the channels to keep on a new connection, read their confirmations, then close the old connection"}
	errPushInMulti      = &detailError{base: ErrPending, detail: "cannot send subscription changes or MONITOR after MULTI: read the EXEC or DISCARD reply first"}
)

func (c *Conn) push(cmd string, do bool) error {
	if do {
		return ErrPushMode
	}
	if c.state&stateMulti != 0 {
		return errPushInMulti
	}
	for _, control := range c.controls {
		if control.op == txMulti {
			return errPushInMulti
		}
	}
	if c.pushes != nil && c.pushes.shard != 0 && is(cmd, "SUNSUBSCRIBE") {
		return errShardUnsubscribe
	}
	c.state |= statePush
	return nil
}

func (c *Conn) sentPush(cmd string, n int) {
	if c.pushes == nil {
		c.pushes = new(pushState)
	}
	for _, kind := range [...]string{"subscribe", "unsubscribe", "psubscribe", "punsubscribe", "ssubscribe", "sunsubscribe", "monitor", "reset"} {
		if is(cmd, kind) {
			c.pushes.cmd, c.pushes.left = kind, n
			return
		}
	}
	c.pushes.cmd = ""
}

func (p *pushState) active() bool {
	return p.monitor || p.channels != 0 || p.patterns != 0 || p.shard != 0
}

// replied reports whether this frame completes a command. Only ordinary
// commands sent before the first push command can make pd greater than one.
func (p *pushState) replied(pd int, r *Reply) (bool, error) {
	if pd > 1 || pd == 0 && p.shard == 0 {
		return pd > 1, nil
	}
	var kind string
	if r.t == ReplyArray && len(r.array) > 0 && r.array[0].t == ReplyBulkString {
		kind = ss(r.array[0].b)
	}
	if p.active() && !p.monitor {
		switch kind {
		case "message", "smessage":
			if (kind == "message" || p.shard != 0) && len(r.array) == 3 && r.array[1].t == ReplyBulkString {
				return false, nil
			}
		case "pmessage":
			if p.patterns != 0 && len(r.array) == 4 && r.array[1].t == ReplyBulkString && r.array[2].t == ReplyBulkString {
				return false, nil
			}
		case "sunsubscribe":
			if p.shard != 0 {
				count, ok := pushAckCount(r)
				if !ok || r.array[1].t != ReplyBulkString {
					return false, ErrProtocol
				}
				p.shard = count
				return false, nil
			}
		}
	}
	if pd == 0 || r.t == ReplyError || p.cmd == "" {
		return pd != 0, nil
	}
	switch p.cmd {
	case "monitor":
		if !r.IsOK() {
			return false, ErrProtocol
		}
		p.monitor = true
	case "reset":
		if r.t == ReplySimpleString && ss(r.b) == "RESET" {
			*p = pushState{}
		}
	default:
		return p.confirm(kind, r)
	}
	return true, nil
}

func (p *pushState) confirm(kind string, r *Reply) (bool, error) {
	if r.t != ReplyArray && r.t != ReplyNil {
		return false, r.mismatch()
	}
	count, ok := pushAckCount(r)
	if !ok || kind != p.cmd {
		return false, ErrProtocol
	}
	switch kind {
	case "subscribe", "unsubscribe":
		count -= p.patterns
		p.channels = count
	case "psubscribe", "punsubscribe":
		count -= p.channels
		p.patterns = count
	default:
		p.shard = count
	}
	unsub := kind == "unsubscribe" || kind == "punsubscribe" || kind == "sunsubscribe"
	if count < 0 || !unsub && (count == 0 || p.left == 0) || r.array[1].t == ReplyNil && (p.left != 0 || count != 0) {
		return false, ErrProtocol
	}
	if p.left == 0 {
		return count == 0, nil
	}
	p.left--
	return p.left == 0, nil
}

func pushAckCount(r *Reply) (int64, bool) {
	if r.t != ReplyArray || len(r.array) != 3 ||
		(r.array[1].t != ReplyBulkString && r.array[1].t != ReplyNil) || r.array[2].t != ReplyInteger || r.array[2].i < 0 {
		return 0, false
	}
	return r.array[2].i, true
}
