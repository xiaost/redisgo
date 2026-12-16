package benchmarks

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	redigo "github.com/gomodule/redigo/redis"
	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"github.com/redis/rueidis"
	"github.com/xiaost/redisgo"
)

const poolSize = 64

var seedOnce sync.Once

func redisAddr() string {
	return os.Getenv("REDIS_ADDR")
}

func mockTCPEnabled() bool {
	v := os.Getenv("MOCK_TCP")
	return v != "" && v != "0"
}

type dialSetup struct {
	addr     string
	realTCP  bool
	liveMode bool // true only when REDIS_ADDR is set (keeps client default timeouts)
	tracker  *ioTracker
	dialNet  func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newDialSetup(tb testing.TB) *dialSetup {
	tb.Helper()
	tracker := &ioTracker{}
	if addr := redisAddr(); addr != "" {
		ensureSeeded(tb)
		var nd net.Dialer
		return &dialSetup{
			addr:     addr,
			realTCP:  true,
			liveMode: true,
			tracker:  tracker,
			dialNet: func(ctx context.Context, network, a string) (net.Conn, error) {
				nc, err := nd.DialContext(ctx, network, a)
				if err != nil {
					return nil, err
				}
				return &countingConn{Conn: nc, cnt: tracker.newCounters()}, nil
			},
		}
	}
	if mockTCPEnabled() {
		srv, err := startMockTCPServer()
		if err != nil {
			tb.Fatalf("start mock TCP server: %v", err)
		}
		tb.Cleanup(srv.close)
		addr := srv.addr()
		var nd net.Dialer
		return &dialSetup{
			addr:    addr,
			realTCP: true,
			tracker: tracker,
			dialNet: func(ctx context.Context, network, a string) (net.Conn, error) {
				nc, err := nd.DialContext(ctx, "tcp", addr)
				if err != nil {
					return nil, err
				}
				return &countingConn{Conn: nc, cnt: tracker.newCounters()}, nil
			},
		}
	}
	return &dialSetup{
		addr:    "127.0.0.1:6379",
		tracker: tracker,
		dialNet: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return newMockConn(tracker.newCounters()), nil
		},
	}
}

func ensureSeeded(tb testing.TB) {
	tb.Helper()
	addr := redisAddr()
	if addr == "" {
		return
	}
	seedOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cli, err := redisgo.Open(addr)
		if err != nil {
			tb.Fatalf("open %s: %v", addr, err)
		}
		defer cli.Close()

		must := func(err error) {
			if err != nil {
				tb.Fatalf("seed %s: %v", addr, err)
			}
		}
		must(cli.Exec(ctx, redisgo.Cmd("SET", keySmall, valSmall)))
		must(cli.Exec(ctx, redisgo.Cmd("SET", keyLarge, valLarge)))
		must(cli.Exec(ctx, redisgo.Cmd("SET", keyCounter, 41)))
		must(cli.Exec(ctx, redisgo.Cmd("MSET",
			keysMGet5[0], "value-01",
			keysMGet5[1], "value-02",
			keysMGet5[3], "value-04",
			keysMGet5[4], "value-05",
		)))
		must(cli.Exec(ctx, redisgo.Cmd("DEL", keysMGet5[2], keyHash, keyHMGet)))
		fields := make([]any, 0, 20)
		for i := range 10 {
			fields = append(fields, fmt.Sprintf("field_%02d", i), fmt.Sprintf("value_%02d_payload", i))
		}
		must(cli.Exec(ctx, redisgo.Cmd("HSET", keyHash, fields)))
		must(cli.Exec(ctx, redisgo.Cmd("HSET", keyHMGet,
			"name", "alice",
			"age", "30",
			"score", "98.5",
			"active", "1",
		)))
		must(cli.Exec(ctx, redisgo.Cmd("SET", keyTxA, 0)))
		must(cli.Exec(ctx, redisgo.Cmd("SET", keyTxB, 0)))
	})
}

func openRedisgo(tb testing.TB) (*redisgo.Client, *ioTracker) {
	tb.Helper()
	ds := newDialSetup(tb)
	opts := []redisgo.Option{
		redisgo.WithNetDialer(ds.dialNet),
		redisgo.WithMaxIdle(poolSize),
		redisgo.WithMaxActive(poolSize),
	}
	if !ds.liveMode {
		opts = append(opts, redisgo.WithReadTimeout(0), redisgo.WithWriteTimeout(0))
	}
	cli, err := redisgo.Open(ds.addr, opts...)
	if err != nil {
		tb.Fatal(err)
	}
	if err := cli.Exec(context.Background(), redisgo.Cmd("PING")); err != nil {
		cli.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() { cli.Close() })
	return cli, ds.tracker
}

func openRedigo(tb testing.TB) (*redigo.Pool, *ioTracker) {
	tb.Helper()
	ds := newDialSetup(tb)
	pool := &redigo.Pool{
		MaxIdle:   poolSize,
		MaxActive: poolSize,
		Wait:      true,
		Dial: func() (redigo.Conn, error) {
			nc, err := ds.dialNet(context.Background(), "tcp", ds.addr)
			if err != nil {
				return nil, err
			}
			return redigo.NewConn(nc, 0, 0), nil
		},
	}
	c := pool.Get()
	if _, err := c.Do("PING"); err != nil {
		c.Close()
		pool.Close()
		tb.Fatal(err)
	}
	c.Close()
	tb.Cleanup(func() { pool.Close() })
	return pool, ds.tracker
}

func openGoRedis(tb testing.TB) (*goredis.Client, *ioTracker) {
	tb.Helper()
	ds := newDialSetup(tb)
	opts := &goredis.Options{
		Addr:     ds.addr,
		PoolSize: poolSize,
		Dialer:   ds.dialNet,
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	}
	if !ds.liveMode {
		opts.ReadTimeout = -1
		opts.WriteTimeout = -1
	}
	cli := goredis.NewClient(opts)
	if err := cli.Ping(context.Background()).Err(); err != nil {
		cli.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() { cli.Close() })
	return cli, ds.tracker
}

func openRueidis(tb testing.TB) (rueidis.Client, *ioTracker) {
	tb.Helper()
	ds := newDialSetup(tb)
	opt := rueidis.ClientOption{
		InitAddress:       []string{ds.addr},
		DisableCache:      true,
		ForceSingleClient: true,
		DialCtxFn: func(ctx context.Context, addr string, dialer *net.Dialer, tlsConfig *tls.Config) (net.Conn, error) {
			return ds.dialNet(ctx, "tcp", addr)
		},
	}
	if !ds.liveMode {
		opt.ConnWriteTimeout = time.Hour
	}
	cli, err := rueidis.NewClient(opt)
	if err != nil {
		tb.Fatal(err)
	}
	if err := cli.Do(context.Background(), cli.B().Ping().Build()).Error(); err != nil {
		cli.Close()
		tb.Fatal(err)
	}
	// Warm all multiplexed pipeline connections (default PipelineMultiplex=2 => 4
	// wires selected randomly for keyed commands; PING has NoSlot and only dials wire 0).
	for range 64 {
		if err := cli.Do(context.Background(), cli.B().Get().Key(keySmall).Build()).Error(); err != nil {
			cli.Close()
			tb.Fatal(err)
		}
	}
	tb.Cleanup(func() { cli.Close() })
	return cli, ds.tracker
}
