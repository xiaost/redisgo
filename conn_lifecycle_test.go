package redisgo

import (
	"context"
	"fmt"
	"testing"
)

func TestClientDialCancellation(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("before=%v", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wire := new(scriptedConn)
			calls := 0
			cli, err := Open("", WithDialer(func(context.Context) (*Conn, error) {
				calls++
				cancel()
				return NewConn(wire)
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			if before {
				cancel()
			}
			conn, err := cli.Dial(ctx)
			if conn != nil {
				defer conn.Close()
			}
			if err != context.Canceled || conn != nil || before && calls != 0 || !before && (calls != 1 || !wire.closed) {
				t.Fatalf("conn=%p, err=%v, dials=%d, closed=%v", conn, err, calls, wire.closed)
			}
		})
	}
}

func TestClientCloseDuringDial(t *testing.T) {
	wire := new(scriptedConn)
	var cli *Client
	var err error
	cli, err = Open("", WithDialer(func(context.Context) (*Conn, error) {
		cli.Close()
		return NewConn(wire)
	}))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := cli.Dial(t.Context())
	if err != ErrClosed || conn != nil || !wire.closed {
		t.Fatalf("conn=%p, err=%v, closed=%v", conn, err, wire.closed)
	}
}
