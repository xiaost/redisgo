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
		must(cli.Exec(ctx, "SET", keySmall, valSmall))
		must(cli.Exec(ctx, "SET", keyLarge, valLarge))
		must(cli.Exec(ctx, "SET", keyCounter, 41))
		must(cli.Exec(ctx, "MSET",
			keysMGet5[0], "value-01",
			keysMGet5[1], "value-02",
			keysMGet5[3], "value-04",
			keysMGet5[4], "value-05",
		))
		must(cli.Exec(ctx, "DEL", keysMGet5[2], keyHash, keyHMGet))
		h := make(map[string]string, 10)
		for i := range 10 {
			h[fmt.Sprintf("field_%02d", i)] = fmt.Sprintf("value_%02d_payload", i)
		}
		must(cli.Exec(ctx, "HSET", keyHash, h))
		must(cli.Exec(ctx, "HSET", keyHMGet,
			"name", "alice",
			"age", "30",
			"score", "98.5",
			"active", "1",
		))
		must(cli.Exec(ctx, "SET", keyTxA, 0))
		must(cli.Exec(ctx, "SET", keyTxB, 0))
	})
}

func openRedisgo(tb testing.TB) *redisgo.Client {
	tb.Helper()
	ensureSeeded(tb)
	var (
		cli *redisgo.Client
		err error
	)
	if addr := redisAddr(); addr != "" {
		cli, err = redisgo.Open(addr,
			redisgo.WithMaxIdle(poolSize),
			redisgo.WithMaxActive(poolSize),
		)
	} else {
		cli, err = redisgo.Open("",
			redisgo.WithDialer(func(ctx context.Context) (*redisgo.Conn, error) {
				return redisgo.NewConn(newMockConn(), redisgo.WithReadTimeout(0), redisgo.WithWriteTimeout(0))
			}),
			redisgo.WithMaxIdle(poolSize),
			redisgo.WithMaxActive(poolSize),
		)
	}
	if err != nil {
		tb.Fatal(err)
	}
	if err := cli.Ping(context.Background()); err != nil {
		cli.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() { cli.Close() })
	return cli
}

func openRedigo(tb testing.TB) *redigo.Pool {
	tb.Helper()
	ensureSeeded(tb)
	addr := redisAddr()
	pool := &redigo.Pool{
		MaxIdle:   poolSize,
		MaxActive: poolSize,
		Wait:      true,
		Dial: func() (redigo.Conn, error) {
			if addr != "" {
				return redigo.Dial("tcp", addr)
			}
			return redigo.NewConn(newMockConn(), 0, 0), nil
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
	return pool
}

func openGoRedis(tb testing.TB) *goredis.Client {
	tb.Helper()
	ensureSeeded(tb)
	opts := &goredis.Options{
		Addr:     "127.0.0.1:6379",
		PoolSize: poolSize,
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	}
	if addr := redisAddr(); addr != "" {
		opts.Addr = addr
	} else {
		opts.ReadTimeout = -1
		opts.WriteTimeout = -1
		opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return newMockConn(), nil
		}
	}
	cli := goredis.NewClient(opts)
	if err := cli.Ping(context.Background()).Err(); err != nil {
		cli.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() { cli.Close() })
	return cli
}

func openRueidis(tb testing.TB) rueidis.Client {
	tb.Helper()
	ensureSeeded(tb)
	opt := rueidis.ClientOption{
		InitAddress:       []string{"127.0.0.1:6379"},
		DisableCache:      true,
		ForceSingleClient: true,
	}
	if addr := redisAddr(); addr != "" {
		opt.InitAddress = []string{addr}
	} else {
		opt.ConnWriteTimeout = time.Hour
		opt.DialCtxFn = func(ctx context.Context, addr string, dialer *net.Dialer, tlsConfig *tls.Config) (net.Conn, error) {
			return newMockConn(), nil
		}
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
	return cli
}
