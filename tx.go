package redisgo

import (
	"errors"
	"strconv"
)

var (
	errTxInProgress = errors.New("redisgo: transaction already in progress")
	errTxFinished   = errors.New("redisgo: transaction already finished")
	errTxControlCmd = errors.New("redisgo: MULTI, EXEC, DISCARD, and RESET cannot be queued in a Tx")
	errTxOpen       = errors.New("redisgo: MULTI without EXEC: the commands after it did not run")
	errTxUnread     = errors.New("redisgo: a transaction after WATCH has unread replies, so whether it ran is not known: use Tx, or read the reply of EXEC")
)

// Tx represents a Redis MULTI/EXEC transaction inside a Client.Tx or Conn.Tx
// callback. Commands queued with Send record sticky errors. Unless the callback
// called Exec, ExecScan, ExecReply, or Discard itself, the transaction is
// committed with Exec when the callback returns nil, and discarded when it
// returns an error or a queued Send failed.
type Tx struct {
	c            *Conn
	err          error
	n            int // queued commands (excluding MULTI)
	writesBefore uint64
	preBuffered  int
	preState     uint8
	preEnds      uint8
	preEndsIn    int
	done         bool
}

// Send queues a command inside the transaction. If an earlier Send failed,
// Send is a no-op and preserves that error.
func (tx *Tx) Send(cmd string, args ...any) {
	if tx == nil || tx.err != nil {
		return
	}
	if tx.c == nil {
		tx.err = ErrClosed
		return
	}
	if tx.done {
		tx.err = errTxFinished
		return
	}
	if len(cmd) >= 4 && len(cmd) <= 7 && isAny(cmd, "MULTI", "EXEC", "DISCARD", "RESET") {
		tx.err = errTxControlCmd
		return
	}
	if err := tx.c.send(cmd, args, sendReply); err != nil {
		tx.err = err
		return
	}
	tx.n++
}

// SendEvalSHA queues an EVALSHA command for sc inside the transaction. If
// Redis does not have the script, that command alone fails with NOSCRIPT
// when the transaction runs, and the others take effect: call LoadScript
// first, or use SendEval.
func (tx *Tx) SendEvalSHA(sc *Script, keys []string, args ...any) {
	if tx == nil || tx.err != nil {
		return
	}
	if sc == nil {
		tx.err = errNilScript
		return
	}
	tx.Send("EVALSHA", sc.hash, len(keys), keys, flatArgs(args))
}

// SendEval queues an EVAL command for sc inside the transaction.
func (tx *Tx) SendEval(sc *Script, keys []string, args ...any) {
	if tx == nil || tx.err != nil {
		return
	}
	if sc == nil {
		tx.err = errNilScript
		return
	}
	tx.Send("EVAL", sc.src, len(keys), keys, flatArgs(args))
}

// Err returns the sticky Send error, the underlying connection's fatal error,
// or ErrClosed if tx has no underlying connection.
func (tx *Tx) Err() error {
	if tx == nil || tx.c == nil {
		return ErrClosed
	}
	if tx.err != nil {
		return tx.err
	}
	return tx.c.Err()
}

// Len returns the number of commands queued in this transaction (excluding MULTI).
func (tx *Tx) Len() int {
	if tx == nil {
		return 0
	}
	return tx.n
}

func (tx *Tx) execRaw() (*Reply, error) {
	if tx == nil || tx.c == nil {
		return nil, ErrClosed
	}
	if tx.done {
		return nil, errTxFinished
	}
	if tx.err != nil {
		return nil, tx.err
	}
	tx.done = true
	if err := tx.c.send("EXEC", nil, sendReply); err != nil {
		return nil, err
	}
	// Drain MULTI (+OK) and all queued command (+QUEUED) replies.
	var queueErr error
	for range 1 + tx.n {
		r, err := tx.c.recvScratch()
		if err != nil {
			return nil, err
		}
		if queueErr == nil && r.t == ReplyError {
			queueErr = RedisError(r.b)
		}
		tx.c.done()
	}
	// Read the EXEC reply itself.
	r, err := tx.c.recvScratch()
	if err != nil {
		return nil, err
	}
	if r.t == ReplyNil {
		tx.c.done()
		return nil, ErrTxAborted
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		tx.c.done()
		if queueErr != nil {
			return nil, queueErr
		}
		return nil, re
	}
	if queueErr != nil {
		tx.c.done()
		return nil, queueErr
	}
	return r, nil
}

// Exec commits the transaction, drains MULTI and QUEUED replies, and checks
// every command reply inside EXEC for a RedisError. If Redis aborted the
// transaction due to a WATCH conflict, Exec returns ErrTxAborted.
func (tx *Tx) Exec() error {
	r, err := tx.execRaw()
	if err != nil {
		return err
	}
	var elemErr error
	if r.t == ReplyArray {
		elemErr = r.errIn()
	} else {
		elemErr = errGot[r.t]
	}
	tx.c.done()
	return elemErr
}

// ExecScan commits the transaction and unpacks the EXEC reply array strictly
// positionally into dest using Reply.ScanElements. Passing nil skips a command
// result while still surfacing any RedisError in that slot, as in those after
// the last of dest. More destinations than commands, or one that Scan cannot
// fill, of another type or a nil pointer, fail before anything is committed;
// any other unpacking error does not undo the commit. ExecReply reads the
// replies in place, for nested replies or to avoid copies.
func (tx *Tx) ExecScan(dest ...any) error {
	if tx != nil && tx.c != nil && tx.err == nil && !tx.done {
		if len(dest) > tx.n {
			tx.err = invalidArg(strconv.Itoa(len(dest)) + " destinations for " + strconv.Itoa(tx.n) + " queued commands")
		} else {
			tx.err = checkDest(dest)
		}
	}
	r, err := tx.execRaw()
	if err != nil {
		return err
	}
	err = r.ScanElements(dest...)
	for i := len(dest); err == nil && i < len(r.array); i++ {
		err = r.array[i].errIn()
	}
	tx.c.done()
	return err
}

// ExecReply commits the transaction and passes the EXEC array Reply to fn, to
// read the replies in place or to read nested ones; ExecScan is simpler.
// Do not retain *Reply or slices from RawBytes or Array beyond fn.
func (tx *Tx) ExecReply(fn func(r *Reply) error) error {
	if fn == nil {
		return errNilFunc
	}
	r, err := tx.execRaw()
	if err != nil {
		return err
	}
	defer tx.c.done()
	tx.c.hold |= holdReply
	return fn(r)
}

// Discard aborts the transaction without committing. If no bytes were flushed
// to the network yet, the buffered MULTI and queued commands are discarded
// locally with zero round-trips; otherwise DISCARD is sent so the connection
// stays clean and reusable.
func (tx *Tx) Discard() error {
	if tx == nil || tx.c == nil {
		return ErrClosed
	}
	if tx.done {
		return nil
	}
	tx.done = true
	if tx.c.writes == tx.writesBefore && tx.preBuffered == 0 && tx.c.err == nil {
		tx.c.bw.Reset(tx.c.conn)
		tx.c.pd = 0
		tx.c.state = tx.preState
		tx.c.ends = tx.preEnds
		tx.c.endsIn = tx.preEndsIn
		return nil
	}
	if err := tx.c.dead(); err != nil {
		return err
	}
	if err := tx.c.send("DISCARD", nil, sendReply); err != nil {
		return err
	}
	// Drain MULTI + tx.n queued commands + DISCARD reply.
	var firstErr error
	for range 1 + tx.n + 1 {
		r, err := tx.c.recvScratch()
		if err != nil {
			return err
		}
		if firstErr == nil && r.t == ReplyError {
			firstErr = RedisError(r.b)
		}
		tx.c.done()
	}
	return firstErr
}
