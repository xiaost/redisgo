package redisgo

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRefusalComesFirst(t *testing.T) {
	badCmd, badDest := Cmd("GET", struct{}{}), new(time.Duration)
	wantCmd, wantDest := "redisgo: invalid argument: args[0] (struct {}): unsupported type", "redisgo: invalid argument: dest[0] (*time.Duration)"
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	makeReceiver := func(forClient bool, state string) (reflect.Value, *scriptedConn) {
		wire := &scriptedConn{}
		if state == "nil" {
			if forClient {
				return reflect.ValueOf((*Client)(nil)), wire
			}
			return reflect.ValueOf((*Conn)(nil)), wire
		}
		if state == "zero" {
			if forClient {
				return reflect.ValueOf(new(Client)), wire
			}
			return reflect.ValueOf(new(Conn)), wire
		}
		c, err := NewConn(wire)
		mustNoErr(t, err)
		if forClient {
			if state == "busy" {
				return reflect.Value{}, nil
			}
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				if state == "closed" {
					return nil, net.ErrClosed
				}
				return c, nil
			}))
			mustNoErr(t, err)
			if state == "closed" {
				cli.Close()
			}
			return reflect.ValueOf(cli), wire
		}
		if state == "busy" {
			mustNoErr(t, sendRaw(c, "PING"))
			wire.written.Reset()
		} else if state == "closed" {
			c.Close()
		}
		return reflect.ValueOf(c), wire
	}

	checked := 0
	for _, recv := range []reflect.Type{reflect.TypeFor[*Conn](), reflect.TypeFor[*Client]()} {
		for i := range recv.NumMethod() {
			m := recv.Method(i)
			takesCmd := false
			for j := 1; j < m.Type.NumIn(); j++ {
				takesCmd = takesCmd || m.Type.In(j) == reflect.TypeFor[Command]()
			}
			if !takesCmd {
				continue
			}
			for _, dest := range []bool{false, true} {
				if dest && m.Name != "Scan" {
					continue
				}
				for _, state := range []string{"open", "busy", "closed", "zero", "nil"} {
					for ctxName, ctx := range map[string]context.Context{"Background": context.Background(), "ended": ended} {
						receiver, wire := makeReceiver(recv == reflect.TypeFor[*Client](), state)
						if wire == nil {
							continue
						}
						args := []reflect.Value{receiver}
						for j := 1; j < m.Type.NumIn(); j++ {
							in := m.Type.In(j)
							switch {
							case in == reflect.TypeFor[context.Context]():
								args = append(args, reflect.ValueOf(&ctx).Elem())
							case in == reflect.TypeFor[Command]() && dest:
								args = append(args, reflect.ValueOf(Cmd("GET", "k")))
							case in == reflect.TypeFor[Command]():
								args = append(args, reflect.ValueOf(badCmd))
							case m.Type.IsVariadic() && j == m.Type.NumIn()-1 && dest:
								args = append(args, reflect.ValueOf(any(badDest)))
							case m.Type.IsVariadic() && j == m.Type.NumIn()-1:
								args = append(args, reflect.ValueOf(any(new(string))))
							default:
								args = append(args, argFor(in))
							}
						}
						outs := m.Func.Call(args)
						err, _ := outs[len(outs)-1].Interface().(error)
						want := wantCmd
						if dest {
							want = wantDest
						}
						what := m.Name + " of " + recv.Elem().Name() + ", " + state + ", ctx " + ctxName
						if !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), want) {
							t.Errorf("%s: %v, want %s", what, err, want)
						}
						if wire.written.Len() != 0 {
							t.Errorf("%s wrote %q", what, wire.written.String())
						}
						checked++
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no method takes a Command")
	}

	for _, ending := range []bool{false, true} {
		for _, tc := range []struct {
			name, want, replies string
			fn                  func(ctx context.Context, c *Conn, end func()) error
		}{
			{"Pipeline.Send", wantCmd, "", func(ctx context.Context, c *Conn, end func()) error {
				return c.Pipeline(ctx, func(p Pipeline) error { end(); p.Send(badCmd); return p.Err() })
			}},
			{"Tx.Send", wantCmd, "", func(ctx context.Context, c *Conn, end func()) error {
				return c.Tx(ctx, func(tx Tx) error { end(); tx.Send(badCmd); return tx.Err() })
			}},
			{"Tx.ExecScan", wantDest, "", func(ctx context.Context, c *Conn, end func()) error {
				return c.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", "k")); end(); return tx.ExecScan(badDest) })
			}},
			{"Tx.ExecScan kept", wantDest, "", func(ctx context.Context, c *Conn, _ func()) error {
				var kept Tx
				if err := c.Tx(ctx, func(tx Tx) error { kept = tx; return tx.Discard() }); err != nil {
					return err
				}
				return kept.ExecScan(badDest)
			}},
			{"Pipeline.RecvScan", wantDest, "-ERR no\r\n", func(ctx context.Context, c *Conn, end func()) error {
				return c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("GET", "k")); end(); return p.RecvScan(badDest) })
			}},
			{"Reply.Scan error", wantDest, "*1\r\n-ERR no\r\n", func(ctx context.Context, c *Conn, _ func()) error {
				return c.Pipeline(ctx, func(p Pipeline) error {
					p.Send(Cmd("GET", "k"))
					return p.RecvReply(func(r *Reply) error {
						if a, err := r.Array(); err != nil {
							return err
						} else {
							return a[0].Scan(badDest)
						}
					})
				})
			}},
			{"Reply.Scan array+error", "redisgo: invalid argument: dest[1] (*time.Duration)", "*2\r\n-ERR no\r\n$1\r\nb\r\n", func(ctx context.Context, c *Conn, _ func()) error {
				return c.Pipeline(ctx, func(p Pipeline) error {
					p.Send(Cmd("MGET", "a", "b"))
					return p.RecvReply(func(r *Reply) error { return r.Scan(new(string), badDest) })
				})
			}},
		} {
			c, err := NewConn(&scriptedConn{data: []byte(tc.replies)})
			mustNoErr(t, err)
			use, end := context.Background(), func() {}
			if ending {
				var cancel context.CancelFunc
				use, cancel = context.WithCancel(use)
				end = cancel
				defer cancel()
			}
			if err := tc.fn(use, c, end); !errors.Is(err, ErrInvalidArgument) || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("%s (ending=%v): %v, want %s", tc.name, ending, err, tc.want)
			}
			c.Close()
		}
	}
}
