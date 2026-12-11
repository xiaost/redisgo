package redisgo

import (
	"context"
	"errors"
	"io"
	"strconv"
)

var (
	errTxInProgress = errors.New("redisgo: transaction already in progress")
	errTxFinished   = errors.New("redisgo: transaction already finished")
	errTxControlCmd = errors.New("redisgo: MULTI, EXEC, DISCARD, WATCH, QUIT, and RESET cannot be queued in a Tx")
	errTxOpen       = errors.New("redisgo: MULTI without EXEC: the commands after it did not run")
	errTxUnread     = errors.New("redisgo: a transaction after WATCH has unread replies, so whether it ran is not known: use Tx, or read the reply of EXEC")
	multiFrame      = []byte("*1\r\n$5\r\nMULTI\r\n")
)

// Tx represents a Redis MULTI/EXEC transaction inside a Client.Tx or Conn.Tx
// callback. Commands queued with Send record sticky errors. Unless the callback
// called Exec, ExecScan, ExecReply, or Discard itself, the transaction is
// committed with Exec when the callback returns nil, and discarded when it
// returns an error or a queued Send failed. Before the first write of queued
// commands (which can happen during Send), Tx sends MULTI alone and waits for
// +OK. A successful commit therefore takes at least two round trips. Discard
// before the buffer spills still writes nothing. A Pipeline can batch manual
// transaction controls without this check; if MULTI fails, subsequent commands
// in that batch can run outside a transaction. Cancellation of the Tx context
// or the enclosing Client context before commit discards unsent commands.
// A cancelable context interrupts the wait for the complete MULTI reply;
// watching it during that round trip may allocate.
// If MULTI was already written, cancellation closes the Conn without EXEC.
// Once sent, EXEC cannot be undone; if its reply is lost, the outcome is
// unknown. An invalid EXEC reply type or array length closes the Conn with
// ErrProtocol before results are passed to the caller. If Redis refuses to
// end the transaction, the Conn is closed so later calls cannot accidentally
// queue commands in it. Copies refer to the same transaction; use Tx only
// during its callback, and not concurrently.
type Tx struct {
	c  *Conn
	id uint64
}

type transaction struct {
	Tx
	inner      context.Context
	err        error
	n          int // queued commands (excluding MULTI)
	preState   uint8
	local      bool
	done       bool
	cancelable bool
}

// Write is the gate for every physical write, including direct and streamed
// commands that bypass the buffer. It never flushes the writer that called it.
func (tx *transaction) Write(data []byte) (int, error) {
	if err := tx.contextErr(); err != nil {
		return 0, err
	}
	if tx.local {
		if err := tx.open(); err != nil {
			return 0, err
		}
	}
	return tx.c.conn.Write(data)
}

// open writes MULTI directly, without re-entering the pending write.
func (tx *transaction) open() error {
	conn := tx.c
	tx.local = false
	conn.writes++
	n, err := conn.conn.Write(multiFrame)
	if err != nil {
		return err
	}
	if n != len(multiFrame) {
		return io.ErrShortWrite
	}
	conn.br.reclaim()
	conn.br.disarm()
	var watches readWatches
	if tx.cancelable {
		watches = conn.watchRead(tx.inner)
	}
	line, err := conn.br.Readline()
	if tx.cancelable {
		canceled := watches.end()
		if canceled != nil {
			conn.br.canceled.Store(false)
			return canceled
		}
		if canceled = tx.checkContexts(); canceled != nil {
			return canceled
		}
	}
	if err != nil {
		return err
	}
	conn.br.drop()
	if len(line) > 2 && line[0] == '-' {
		return RedisError(line[1 : len(line)-2])
	}
	if string(line) != "+OK\r\n" {
		return ErrProtocol
	}
	conn.received(&Reply{t: ReplySimpleString, b: line[1:3]})
	if err := conn.armWrite(); err != nil {
		return err
	}
	return tx.contextErr()
}

func (tx *Tx) active() *transaction {
	if tx == nil || tx.c == nil || tx.c.tx.id != tx.id {
		return nil
	}
	return &tx.c.tx
}

func (tx *transaction) contextErr() error {
	if !tx.cancelable {
		return nil
	}
	return tx.checkContexts()
}

func (tx *transaction) checkContexts() error {
	if tx.inner != nil {
		if err := tx.inner.Err(); err != nil {
			return err
		}
	}
	if outer := tx.c.cctx; outer != nil {
		return outer.Err()
	}
	return nil
}

// Send queues a command inside the transaction. If an earlier Send failed,
// Send is a no-op and preserves that error. To watch keys, use Client.Watch
// or send WATCH before calling Conn.Tx.
func (handle *Tx) Send(cmd string, args ...any) {
	tx := handle.active()
	if tx == nil || tx.err != nil {
		return
	}
	if tx.done {
		tx.err = errTxFinished
		return
	}
	switch len(cmd) {
	case 4, 5, 7:
		if isAny(cmd, "MULTI", "EXEC", "DISCARD", "RESET", "WATCH", "QUIT") {
			tx.err = errTxControlCmd
			return
		}
	}
	if err := tx.contextErr(); err != nil {
		_ = tx.discard(err)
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
func (handle *Tx) SendEvalSHA(sc *Script, keys []string, args ...any) {
	tx := handle.active()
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
func (handle *Tx) SendEval(sc *Script, keys []string, args ...any) {
	tx := handle.active()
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
func (handle *Tx) Err() error {
	tx := handle.active()
	if tx == nil {
		return ErrClosed
	}
	if tx.err != nil {
		return tx.err
	}
	return tx.c.Err()
}

// Len returns the number of commands queued in this transaction (excluding MULTI).
func (handle *Tx) Len() int {
	tx := handle.active()
	if tx == nil {
		return 0
	}
	return tx.n
}

func (tx *transaction) execRaw() (*Reply, error) {
	if tx == nil {
		return nil, ErrClosed
	}
	if tx.err != nil {
		return nil, tx.err
	}
	if tx.done {
		return nil, errTxFinished
	}
	if err := tx.contextErr(); err != nil {
		return nil, tx.discard(err)
	}
	tx.done = true
	if tx.c.bw.Available() < len("*1\r\n$4\r\nEXEC\r\n") {
		if err := tx.c.flush(); err != nil {
			return nil, err
		}
	}
	if err := tx.c.send("EXEC", nil, sendReply); err != nil {
		return nil, err
	}
	if tx.cancelable && tx.c.bw.Buffered() != 0 {
		if err := tx.checkContexts(); err != nil {
			return nil, tx.discard(err)
		}
	}
	queueErr, err := tx.readQueued()
	if err != nil {
		return nil, err
	}
	// Read the EXEC reply itself.
	r, err := tx.recvExec()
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

// readQueued consumes only the replies to Send. open consumes the MULTI
// acknowledgement during the first write, even if a read triggered it.
func (tx *transaction) readQueued() (queueErr, fatal error) {
	for range tx.n {
		reply, err := tx.c.recvScratch()
		if err != nil {
			return nil, err
		}
		if reply.t == ReplyError {
			if queueErr == nil {
				queueErr = RedisError(reply.b)
			}
		} else if !reply.queued() {
			tx.c.done()
			return nil, tx.c.seterr(ErrProtocol)
		}
		tx.c.done()
	}
	return queueErr, nil
}

func (tx *transaction) recvExec() (*Reply, error) {
	conn := tx.c
	kind, header, err := conn.recvHeader()
	if err != nil {
		return nil, err
	}
	if kind == '*' {
		count, err := parseLen(header)
		if err != nil || count != -1 && count != tx.n {
			return nil, conn.seterr(ErrProtocol)
		}
	} else if kind != '-' {
		return nil, conn.seterr(ErrProtocol)
	}
	reply := &conn.reply
	if err := conn.readAfterHeader(reply, kind, header, 0); err != nil {
		conn.done()
		return nil, conn.seterr(err)
	}
	conn.br.drop()
	conn.received(reply)
	return reply, nil
}

// Exec commits the transaction, drains MULTI and QUEUED replies, and checks
// every command reply inside EXEC for a RedisError. If Redis aborted the
// transaction due to a WATCH conflict, Exec returns ErrTxAborted.
func (tx *Tx) Exec() error {
	r, err := tx.active().execRaw()
	if err != nil {
		return err
	}
	elemErr := r.errIn()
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
func (handle *Tx) ExecScan(dest ...any) error {
	tx := handle.active()
	if tx != nil && tx.err == nil && !tx.done {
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
// A nil fn prevents commit. Do not retain *Reply or slices from RawBytes
// or Array beyond fn.
func (handle *Tx) ExecReply(fn func(r *Reply) error) error {
	tx := handle.active()
	if fn == nil && tx != nil && tx.err == nil && !tx.done {
		tx.err = errNilFunc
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
// stays clean and reusable, unless its context was canceled.
func (handle *Tx) Discard() error {
	tx := handle.active()
	if tx == nil {
		return ErrClosed
	}
	if tx.done {
		return nil
	}
	return tx.discard(tx.contextErr())
}

func (tx *transaction) discard(canceled error) error {
	tx.done = true
	if canceled != nil {
		tx.err = canceled
	}
	if tx.local && tx.c.err == nil {
		tx.resetLocal()
		return canceled
	}
	if err := tx.c.dead(); err != nil {
		return err
	}
	if canceled != nil {
		return tx.c.seterr(canceled)
	}
	if err := tx.c.send("DISCARD", nil, sendReply); err != nil {
		return err
	}
	firstErr, err := tx.readQueued()
	if err != nil {
		return err
	}
	reply, err := tx.c.recvScratch()
	if err != nil {
		return err
	}
	if reply.t == ReplyError {
		if firstErr == nil {
			firstErr = RedisError(reply.b)
		}
	} else if !reply.IsOK() {
		firstErr = tx.c.seterr(ErrProtocol)
	}
	tx.c.done()
	return firstErr
}

func (tx *transaction) resetLocal() {
	tx.c.bw.Reset(tx.c.conn)
	tx.c.pd = 0
	tx.c.state = tx.preState
	tx.c.controls, tx.c.controlIn = nil, 0
}
