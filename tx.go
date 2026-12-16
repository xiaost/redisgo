package redisgo

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
)

var (
	errTxFinished   = refuse("Tx used after Exec, ExecScan, ExecReply, or Discard ended it", "end the transaction once, after the last Send")
	errTxOpen       = errors.New("redisgo: Redis did not end the transaction, so the connection was closed")
	errWatchNested  = refuse("Watch inside Watch", "give all the keys to one Watch")
	errWatchEnded   = refuse("Tx in the callback of Watch after a Tx ended its watch, which would commit unwatched", "call Watch again for each Tx")
	errResetInWatch = refuse("RESET in the callback of Watch, which ends its watch", "send it outside Watch")
	errWatchOpen    = errors.New("redisgo: Watch could not end the watch, so the connection was closed")
	multiFrame      = []byte("*1\r\n$5\r\nMULTI\r\n")
)

// Tx is a Redis MULTI/EXEC transaction inside the callback of Client.Tx or
// Conn.Tx, and only there: a copy kept past the callback, and a zero Tx, are
// closed, also inside a later Tx of the same Conn. Their methods return
// ErrClosed, Send does nothing, and Len returns 0. Copies inside the callback
// refer to the same transaction.
//
// Send queues a command. Exec, ExecScan, and ExecReply commit, and so does
// the callback returning nil; Discard ends the transaction without a commit.
// After a commit or Discard, another Send or commit is refused.
//
// A Send that is refused keeps its error: the Sends after it do nothing, and
// the commit runs nothing and returns it. A Tx runs nothing either if its
// callback returns an error before it committed. Tx sends MULTI and waits for
// its reply before it writes what was queued, so a commit takes two round
// trips at least.
// Once EXEC is sent, it cannot be undone: if its reply is lost, whether it
// ran is unknown, and the Conn is closed.
//
// A Tx is for one goroutine at a time, as its Conn is.
type Tx struct {
	c  *Conn
	id uint64
}

type transaction struct {
	Tx
	inner      context.Context
	err        error
	aborted    error // result of an automatic discard on ctx end during Send
	n          int   // queued commands (excluding MULTI)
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

// open writes MULTI directly, without re-entering the pending write, and
// reads its reply. MULTI is then a command in flight, which the end of the
// context does not end: the deadline of the context or the read timeout
// bounds the wait. What was queued is written only once Redis accepted
// MULTI, and the context has not ended.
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
	line, err := conn.br.Readline()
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
	conn.received()
	if err := conn.armWrite(); err != nil {
		return err
	}
	return tx.contextErr()
}

func (tx Tx) active() *transaction {
	if tx.c == nil || tx.c.tx.c == nil || tx.c.tx.id != tx.id {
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
	if err := tx.c.wctxErr(); err != nil {
		return err
	}
	if outer := tx.c.cctx; outer != nil {
		return outer.Err()
	}
	return nil
}

// Send queues cmd in the transaction. Commands marked with [Command.Blocking]
// and commands Redis runs immediately instead of queuing (such as WATCH,
// RESET, and QUIT) are refused.
func (tx Tx) Send(cmd Command) {
	t := tx.active()
	if t == nil || t.err != nil {
		return
	}
	if t.done {
		t.err = errTxFinished
		return
	}
	if name := cmd.name; len(name) >= 4 && len(name) <= 5 && isAny(name, "RESET", "QUIT") {
		t.err = refuse(strings.ToUpper(name)+" in a Tx, which Redis runs at once instead of queuing it", "send it outside the Tx")
		return
	}
	if err := t.contextErr(); err != nil {
		if usage := t.c.queuedRefusalOr(&cmd, nil); usage != nil {
			t.err = usage
			return
		}
		t.aborted = t.discard(err)
		return
	}
	if err := t.c.enqueue(&cmd, sendQueued); err != nil {
		t.err = err
		return
	}
	t.n++
}

// Err returns the error that stopped Send, ExecScan, ExecReply, or Discard (a
// refusal, ctx.Err(), or an error reply to MULTI), the fatal error of the
// connection, or ErrClosed if tx is closed.
func (tx Tx) Err() error {
	t := tx.active()
	if t == nil {
		return ErrClosed
	}
	if t.err != nil {
		return t.err
	}
	return t.c.Err()
}

// Len returns the number of commands queued, MULTI not included.
func (tx Tx) Len() int {
	t := tx.active()
	if t == nil {
		return 0
	}
	return t.n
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
	tx.done = true
	if err := tx.contextErr(); err != nil {
		return nil, tx.discard(err)
	}
	if tx.c.bw.Available() < len("*1\r\n$4\r\nEXEC\r\n") {
		if err := tx.c.flushOut(); err != nil {
			return nil, err
		}
	}
	if err := tx.c.sendOwn("EXEC"); err != nil {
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
	tx.c.state &^= stateWatch // which EXEC ends
	if r.t == ReplyNil {
		tx.c.releaseReply()
		return nil, ErrTxAborted
	}
	if r.t == ReplyError {
		re := RedisError(r.b)
		if !isExecAbortReply(r) {
			tx.c.seterr(errTxOpen) // EXEC was refused: MULTI is still open
		}
		tx.c.releaseReply()
		if queueErr != nil {
			return nil, queueErr
		}
		return nil, re
	}
	if queueErr != nil {
		tx.c.releaseReply()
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
			tx.c.releaseReply()
			return nil, tx.c.seterr(ErrProtocol)
		}
		tx.c.releaseReply()
	}
	return queueErr, nil
}

func (tx *transaction) recvExec() (*Reply, error) {
	conn := tx.c
	kind, header, err := conn.recvHeader(false)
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
		conn.releaseReply()
		return nil, conn.seterr(err)
	}
	conn.br.drop()
	conn.received()
	return reply, nil
}

// Exec commits the transaction and discards the replies of its commands, a
// nil one included. It returns ErrTxAborted if Redis aborted the
// transaction, and else the first error reply: to a command at queuing, to
// EXEC, or among the replies, at any depth.
func (tx Tx) Exec() error {
	r, err := tx.active().execRaw()
	if err != nil {
		return err
	}
	elemErr := r.errIn()
	tx.c.releaseReply()
	return elemErr
}

// ExecScan commits the transaction and unpacks the reply of each queued
// command into its destination, as Reply.ScanElements does, nil to skip one.
// Another count of destinations, or one that Scan does not take, is refused
// before EXEC is sent; an error of unpacking a reply does not undo the
// commit. ExecReply reads the replies in place.
func (tx Tx) ExecScan(dest ...any) error {
	t := tx.active()
	if bad := checkDest(dest); bad != nil {
		if t != nil && t.err == nil && !t.done {
			t.err = bad
		}
		return bad
	}
	if t != nil && t.err == nil && !t.done && len(dest) != t.n {
		cntErr := refuse("ExecScan of "+strconv.Itoa(len(dest))+" destinations for "+strconv.Itoa(t.n)+" queued commands",
			"give one destination per queued command, nil to skip one")
		t.err = cntErr
		return cntErr
	}
	r, err := t.execRaw()
	if err != nil {
		return err
	}
	err = r.ScanElements(dest...)
	t.c.releaseReply()
	return err
}

// ExecReply commits the transaction and passes the reply of EXEC, an array,
// to fn, as Client.WithReply passes a reply, to read the replies in place or
// to read nested ones; ExecScan is simpler. It returns the errors of Exec, but
// for an error reply among the replies, which is fn's to read. A nil fn
// prevents the commit.
func (tx Tx) ExecReply(fn func(r *Reply) error) error {
	t := tx.active()
	if fn == nil {
		if t != nil && t.err == nil && !t.done {
			t.err = errNilFunc
		}
		return errNilFunc
	}
	r, err := t.execRaw()
	if err != nil {
		return err
	}
	defer t.c.releaseReply() // holdTx keeps the Conn off while fn reads r
	return fn(r)
}

// Discard ends the transaction without a commit, and does nothing once it
// ended. What was queued is dropped, and DISCARD is sent where anything was
// written. If ctx has ended, Discard returns its error, and closes the Conn
// where anything was written, for DISCARD is not sent then.
func (tx Tx) Discard() error {
	t := tx.active()
	if t == nil {
		return ErrClosed
	}
	if t.done {
		return nil
	}
	t.done = true
	if t.aborted != nil {
		return t.aborted
	}
	return t.discard(t.contextErr())
}

func (tx *transaction) discard(canceled error) error {
	if err := tx.c.dead(); err != nil {
		if tx.err == nil {
			tx.err = err
		}
		return err
	}
	if canceled != nil && tx.err == nil {
		tx.err = canceled
	}
	if tx.local {
		tx.resetLocal()
		return canceled
	}
	if err := tx.c.sendOwn("DISCARD"); err != nil {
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
		tx.c.seterr(errTxOpen)
	} else if !reply.IsOK() {
		firstErr = tx.c.seterr(ErrProtocol)
	} else {
		tx.c.state &^= stateWatch // which DISCARD ends
	}
	tx.c.releaseReply()
	return firstErr
}

// unwritten reports whether err, which failed a write while the MULTI of tx
// was unwritten, is the error of a context of tx, which the write gate and
// armWrite return before they write anything. tx then ends as discard ends
// it where nothing was written: what it queued is dropped, and its Conn
// stays open.
func (tx *transaction) unwritten(err error) bool {
	if (tx.inner == nil || err != tx.inner.Err()) &&
		!tx.c.hasWctxErr(err) &&
		(tx.c.cctx == nil || err != tx.c.cctx.Err()) {
		return false
	}
	tx.aborted, tx.err = err, err
	tx.resetLocal()
	return true
}

func (tx *transaction) resetLocal() {
	tx.c.bw.Reset(tx.c.wr)
	tx.c.pd = 0
	tx.c.state = tx.preState
}
