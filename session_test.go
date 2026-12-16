package redisgo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The commands that this package sends itself are refused by every method
// that takes a command, whatever their case and arguments, before anything
// is written.
func TestSessionCommandsRefusedEverywhere(t *testing.T) {
	ctx := context.Background()
	commands := []struct {
		name string
		args []any
	}{
		{"MULTI", []any{"MULTI"}}, {"MULTI", []any{"multi", time.Second}},
		{"EXEC", []any{"Exec"}}, {"DISCARD", []any{"DISCARD"}},
		{"WATCH", []any{"watch", "k"}}, {"WATCH", []any{"WATCH", struct{}{}}},
		{"UNWATCH", []any{"UNWATCH"}}, {"SUBSCRIBE", []any{"subscribe", "ch"}},
		{"SUBSCRIBE", []any{"SUBSCRIBE", map[string]int{"a": 1, "b": 2}}},
		{"PSUBSCRIBE", []any{"PSubscribe", "p*"}}, {"UNSUBSCRIBE", []any{"UNSUBSCRIBE"}},
		{"PUNSUBSCRIBE", []any{"punsubscribe", "p*"}}, {"SSUBSCRIBE", []any{"SSUBSCRIBE", "ch"}},
		{"SUNSUBSCRIBE", []any{"sunsubscribe"}}, {"MONITOR", []any{"monitor"}},
		{"SYNC", []any{"sync"}}, {"PSYNC", []any{"PSYNC", "?", -1}},
		{"REPLCONF", []any{"REPLCONF", "ACK", 0}},
		{"CLIENT REPLY", []any{"CLIENT", "REPLY", "OFF"}}, {"CLIENT REPLY", []any{"client", "reply", "skip"}},
	}
	watched := tcmd(tstr("WATCH"), tstr("w")) + tcmd(tstr("UNWATCH"))
	type entry struct {
		name string
		fn   func(*Client, *Conn, Command) error
	}
	entries := []entry{
		{"Client.Watch Exec", func(cli *Client, _ *Conn, cmd Command) error {
			return cli.Watch(ctx, []string{"w"}, func(c *Conn) error { return c.Exec(ctx, cmd) })
		}},
		{"Conn.Watch Exec", func(_ *Client, conn *Conn, cmd Command) error {
			return conn.Watch(ctx, []string{"w"}, func(c *Conn) error { return c.Exec(ctx, cmd) })
		}},
		{"Client.Pipeline Send", func(cli *Client, _ *Conn, cmd Command) error {
			return cli.Pipeline(ctx, func(p Pipeline) error {
				p.Send(cmd)
				if p.Len() != 0 {
					t.Errorf("Pipeline.Send %s: counted", cmd.name)
				}
				return nil
			})
		}},
		{"Conn.Pipeline Send", func(_ *Client, conn *Conn, cmd Command) error {
			return conn.Pipeline(ctx, func(p Pipeline) error {
				p.Send(cmd)
				p.Send(Cmd("PING"))
				if p.Len() != 0 {
					t.Errorf("Conn.Pipeline.Send %s: counted", cmd.name)
				}
				return nil
			})
		}},
		{"Client.Tx Send", func(cli *Client, _ *Conn, cmd Command) error {
			return cli.Tx(ctx, func(tx Tx) error { tx.Send(cmd); return nil })
		}},
		{"Conn.Tx Send", func(_ *Client, conn *Conn, cmd Command) error {
			return conn.Tx(ctx, func(tx Tx) error { tx.Send(cmd); return tx.Exec() })
		}},
	}
	var curCmd Command
	for name, run := range commanderCalls(ctx, func() Command { return curCmd }, func() { t.Error("called for refused command") }) {
		entries = append(entries,
			entry{"Client." + name, func(cli *Client, _ *Conn, cmd Command) error { curCmd = cmd; return run(cli) }},
			entry{"Conn." + name, func(_ *Client, conn *Conn, cmd Command) error { curCmd = cmd; return run(conn) }},
			entry{"WithConn " + name, func(cli *Client, _ *Conn, cmd Command) error {
				curCmd = cmd
				return cli.WithConn(ctx, func(c *Conn) error { return run(c) })
			}},
		)
	}

	for _, e := range entries {
		var wire *scriptedConn
		cli, _ := Open("", WithDialer(func(context.Context) (*Conn, error) {
			wire = &scriptedConn{data: []byte("+OK\r\n"), loop: true}
			return NewConn(wire, WithReadTimeout(0), WithWriteTimeout(0))
		}))
		cw := &scriptedConn{data: []byte("+OK\r\n"), loop: true}
		conn, _ := NewConn(cw, WithReadTimeout(0), WithWriteTimeout(0))
		for _, tc := range commands {
			cw.written.Reset()
			if wire != nil {
				wire.written.Reset()
			}
			err := e.fn(cli, conn, Cmd(tc.args[0].(string), tc.args[1:]...))
			want := ErrInvalidArgument.Error() + ": " + tc.name + ", "
			if tc.name == "CLIENT REPLY" {
				want = ErrInvalidArgument.Error() + ": " + tc.name + " "
			}
			if !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s %v: got %v, want %q...", e.name, tc.args, err, want)
			}
			written := cw.written.String()
			if wire != nil {
				written += wire.written.String()
			}
			if strings.Contains(e.name, "Watch") && written == watched {
				written = ""
			}
			if written != "" || conn.pd != 0 || conn.state != 0 || conn.bw.Buffered() != 0 || conn.Err() != nil {
				t.Errorf("%s %v: sent %q pd=%d state=%b buf=%d err=%v",
					e.name, tc.args, written, conn.pd, conn.state, conn.bw.Buffered(), conn.Err())
			}
			if st := cli.Stats(); st.Open != st.Idle {
				t.Errorf("%s %v: expect conn pooled, got %+v", e.name, tc.args, st)
			}
		}
		cli.Close()
		conn.Close()
	}

	// Refused command is rejected even with unread pipeline replies.
	conn := newTestConn("+OK\r\n", 0)
	defer conn.Close()
	mustNoErr(t, conn.Pipeline(ctx, func(p Pipeline) error {
		p.Send(Cmd("PING"))
		if err := conn.Exec(ctx, Cmd("MULTI")); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("MULTI with reply unread: %v", err)
		}
		if err := conn.Tx(ctx, func(Tx) error { return nil }); err != ErrPending || p.Len() != 1 {
			t.Fatalf("expect Conn unchanged, got %v, %d unread", err, p.Len())
		}
		return nil
	}))
}
