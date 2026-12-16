package redisgo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/xiaost/redisgo"
)

// The examples without an Output comment need a Redis server: they are
// compiled but not run. Those of a method use this ctx and this client,
// opened as in the package example.
var (
	ctx    context.Context
	client *redisgo.Client
)

func Example() {
	client, err := redisgo.Open("127.0.0.1:6379")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	if err := client.Exec(ctx, redisgo.Cmd("SET", "greeting", "hello", "EX", redisgo.Seconds(time.Minute))); err != nil {
		log.Fatal(err)
	}
	s, err := client.String(ctx, redisgo.Cmd("GET", "greeting"))
	switch {
	case errors.Is(err, redisgo.ErrNil):
		fmt.Println("no such key")
	case err != nil:
		log.Fatal(err)
	default:
		fmt.Println(s)
	}
}

// The calls of go-redis that are written most, each above the call that
// does the same here; each stands alone. rdb is a *redis.Client of
// go-redis.
func Example_goRedis() {
	// redis.NewClient(&redis.Options{Addr: "localhost:6379", DB: 1})
	client, err := redisgo.Open("localhost:6379", redisgo.WithDB(1))
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	// rdb.Get(ctx, "key").Result(), then errors.Is(err, redis.Nil)
	s, err := client.String(ctx, redisgo.Cmd("GET", "key"))
	fmt.Println(s, errors.Is(err, redisgo.ErrNil))
	// rdb.Get(ctx, "n").Int64()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("GET", "n")))
	// rdb.Set(ctx, "key", "value", time.Minute).Err()
	fmt.Println(client.Exec(ctx, redisgo.Cmd("SET", "key", "value", "EX", redisgo.Seconds(time.Minute))))
	// rdb.SetNX(ctx, "lock", "owner", 30*time.Second).Result()
	fmt.Println(client.OK(ctx, redisgo.Cmd("SET", "lock", "owner", "NX", "EX", redisgo.Seconds(30*time.Second))))
	// rdb.Del(ctx, "a", "b").Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("DEL", "a", "b")))
	// rdb.Incr(ctx, "n").Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("INCR", "n")))
	// rdb.Expire(ctx, "key", time.Minute).Result()
	fmt.Println(client.Bool(ctx, redisgo.Cmd("EXPIRE", "key", redisgo.Seconds(time.Minute))))
	// rdb.TTL(ctx, "key").Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("TTL", "key")))
	// rdb.HSet(ctx, "user", "name", "ann", "age", 30).Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("HSET", "user", "name", "ann", "age", 30)))
	// rdb.HGetAll(ctx, "user").Result()
	fmt.Println(client.StringMap(ctx, redisgo.Cmd("HGETALL", "user")))
	// rdb.MGet(ctx, "a", "b").Result()
	var values []redisgo.Optional[string]
	fmt.Println(client.Scan(ctx, redisgo.Cmd("MGET", "a", "b"), &values))
	// rdb.LPush(ctx, "queue", "a", "b").Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("LPUSH", "queue", "a", "b")))
	// rdb.BLPop(ctx, 0, "queue").Result()
	bctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	fmt.Println(client.Strings(bctx, redisgo.Cmd("BLPOP", "queue", 0).Blocking()))
	// rdb.ZAdd(ctx, "rank", redis.Z{Score: 1, Member: "ann"}).Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("ZADD", "rank", 1, "ann")))
	// rdb.ZRangeWithScores(ctx, "rank", 0, -1).Result()
	var members []redisgo.ZMember
	fmt.Println(client.Scan(ctx, redisgo.Cmd("ZRANGE", "rank", 0, -1, "WITHSCORES"), &members))
	// rdb.Publish(ctx, "events", "hi").Result()
	fmt.Println(client.Int64(ctx, redisgo.Cmd("PUBLISH", "events", "hi")))
	// rdb.Eval(ctx, src, []string{"key"}, "arg").Result()
	const src = `return redis.call("SET", KEYS[1], ARGV[1])`
	fmt.Println(client.String(ctx, redisgo.Cmd("EVAL", src, 1, "key", "arg")))
	// redis.NewScript(src).Run(ctx, rdb, []string{"key"}, "arg").Result()
	fmt.Println(client.String(ctx, redisgo.NewScript(src).Cmd([]string{"key"}, "arg")))
	// rdb.Do(ctx, "BF.ADD", "visitors", "ann").Bool()
	fmt.Println(client.Bool(ctx, redisgo.Cmd("BF.ADD", "visitors", "ann")))

	// rdb.Pipelined(ctx, fn)
	var n int64
	err = client.Pipeline(ctx, func(p redisgo.Pipeline) error {
		p.Send(redisgo.Cmd("INCR", "n"))
		p.Send(redisgo.Cmd("EXPIRE", "n", redisgo.Seconds(time.Hour)))
		var err error
		n, err = p.RecvInt64()
		return err // the reply of EXPIRE is read on return
	})
	fmt.Println(n, err)

	// rdb.TxPipelined(ctx, fn)
	err = client.Tx(ctx, func(tx redisgo.Tx) error {
		tx.Send(redisgo.Cmd("INCR", "n"))
		tx.Send(redisgo.Cmd("EXPIRE", "n", redisgo.Seconds(time.Hour)))
		return tx.ExecScan(&n, nil)
	})
	fmt.Println(n, err)

	// rdb.Watch(ctx, fn, "balance")
	err = client.Watch(ctx, []string{"balance"}, func(conn *redisgo.Conn) error {
		balance, err := conn.Int64(ctx, redisgo.Cmd("GET", "balance"))
		if err != nil {
			return err
		}
		return conn.Tx(ctx, func(tx redisgo.Tx) error {
			tx.Send(redisgo.Cmd("SET", "balance", balance*2))
			return nil
		})
	})
	// errors.Is(err, redis.TxFailedErr)
	fmt.Println(errors.Is(err, redisgo.ErrTxAborted))

	// rdb.Scan(ctx, 0, "user:*", 100).Iterator()
	for key, err := range client.ScanKeys(ctx, redisgo.WithMatch("user:*"), redisgo.WithCount(100)) {
		fmt.Println(key, err)
	}

	// rdb.Subscribe(ctx, "events") and pubsub.ReceiveMessage(ctx)
	sub, err := client.Subscribe(ctx, "events")
	if err != nil {
		log.Fatal(err)
	}
	defer sub.Close()
	fmt.Println(sub.Receive(ctx))
}

// Cmd builds any Redis command, including module commands, from its command
// name and arguments.
func ExampleCmd() {
	added, err := client.Bool(ctx, redisgo.Cmd("BF.ADD", "visitors", "ann"))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(added)
}

// A raw time.Duration is refused: Seconds and Milliseconds format whole-unit
// durations explicitly.
func ExampleSeconds() {
	ttl := 90 * time.Second
	err := client.Exec(ctx, redisgo.Cmd("SET", "session:1", "token", "EX", redisgo.Seconds(ttl))) // EX 90
	if err != nil {
		log.Fatal(err)
	}
	err = client.Exec(ctx, redisgo.Cmd("PEXPIRE", "session:1", redisgo.Milliseconds(ttl))) // 90000
	if err != nil {
		log.Fatal(err)
	}
	// For fractional seconds (such as BLPOP 0.5), pass ttl.Seconds().
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err = client.Strings(bctx, redisgo.Cmd("BLPOP", "queue", ttl.Seconds()).Blocking())
	if err != nil {
		log.Fatal(err)
	}
}

// Command.Blocking skips WithReadTimeout while waiting for the first reply
// byte and watches ctx.Done and Client.Close.
func ExampleCommand_Blocking() {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for {
		kv, err := client.Strings(wctx, redisgo.Cmd("BLPOP", "jobs", 0).Blocking())
		if err != nil {
			log.Println("worker stopped:", err)
			return
		}
		fmt.Println("job", kv[1], "from", kv[0])
	}
}

// A call that violates protocol rules fails before I/O, the same with or
// without a server, with an error that says what to write instead.
func Example_refusal() {
	client, err := redisgo.Open("127.0.0.1:6379")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	ctx := context.Background()

	err = client.Exec(ctx, redisgo.Cmd("EXPIRE", "session:1", 90*time.Second))
	fmt.Println(errors.Is(err, redisgo.ErrInvalidArgument))
	fmt.Println(err)
	err = client.Exec(ctx, redisgo.Cmd("SET", "session:1", "token", "EX", redisgo.Seconds(1500*time.Millisecond)))
	fmt.Println(err)
	// Output:
	// true
	// redisgo: invalid argument: args[1] (time.Duration): no unit: pass Seconds(v) or Milliseconds(v) or v.Seconds()
	// redisgo: invalid argument: args[3] (redisgo.Seconds): 1.5s is not a whole number of seconds: pass Seconds(time.Duration(v).Truncate(time.Second)) or Seconds(time.Duration(v).Round(time.Second)) or time.Duration(v).Seconds()
}

// OK reports whether SET with NX set the key: Exec would return ErrNil when
// it did not.
func ExampleClient_OK() {
	locked, err := client.OK(ctx, redisgo.Cmd("SET", "lock:order:42", "owner", "NX", "EX", redisgo.Seconds(30*time.Second)))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(locked)
}

func ExampleClient_Scan() {
	var (
		name string
		age  int
		nick redisgo.Optional[string] // Valid is false if the field is missing
	)
	err := client.Scan(ctx, redisgo.Cmd("HMGET", "user:1", "name", "age", "nick"), &name, &age, &nick)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(name, age, nick.Valid)
}

// A slice of pairs keeps the order of a sorted set, which a map would lose.
func ExampleClient_Scan_pairs() {
	var top []redisgo.ZMember
	err := client.Scan(ctx, redisgo.Cmd("ZRANGE", "rank", 0, 9, "REV", "WITHSCORES"), &top)
	if err != nil {
		log.Fatal(err)
	}
	for i, m := range top {
		fmt.Println(i+1, m.Member, m.Score)
	}
}

// A hot path that reads many values can reuse one buffer instead of
// allocating a string per call.
func ExampleClient_AppendBytes() {
	var buf []byte
	for _, key := range []string{"k1", "k2", "k3"} {
		var err error
		buf, err = client.AppendBytes(ctx, buf[:0], redisgo.Cmd("GET", key))
		switch {
		case errors.Is(err, redisgo.ErrNil):
			fmt.Println(key, "is missing")
		case err != nil:
			log.Fatal(err)
		default:
			fmt.Printf("%s=%s\n", key, buf)
		}
	}
}

func ExampleClient_WithReply() {
	var profile struct{ Name string }
	err := client.WithReply(ctx, redisgo.Cmd("GET", "user:1:json"), func(r *redisgo.Reply) error {
		raw, err := r.RawBytes() // valid only inside this callback
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &profile)
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(profile.Name)
}

func ExampleClient_Pipeline() {
	var hits int64
	err := client.Pipeline(ctx, func(p redisgo.Pipeline) error {
		p.Send(redisgo.Cmd("SET", "k", "v"))
		p.Send(redisgo.Cmd("INCR", "hits"))
		p.Send(redisgo.Cmd("EXPIRE", "hits", redisgo.Seconds(time.Minute)))

		if err := p.Skip(1); err != nil { // the reply of SET
			return err
		}
		var err error
		hits, err = p.RecvInt64()
		return err // the reply of EXPIRE is read on return
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(hits)
}

func ExampleClient_Tx() {
	var a, b int64
	err := client.Tx(ctx, func(tx redisgo.Tx) error {
		tx.Send(redisgo.Cmd("DECRBY", "balance:a", 50))
		tx.Send(redisgo.Cmd("INCRBY", "balance:b", 50))
		return tx.ExecScan(&a, &b)
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(a, b)
}

// Watch fails with ErrTxAborted when a watched key changed before the
// transaction ran, in which case the whole operation is retried.
func ExampleClient_Watch() {
	transfer := func(conn *redisgo.Conn) error {
		balance, err := conn.Int64(ctx, redisgo.Cmd("GET", "balance:a"))
		if err != nil {
			return err
		}
		if balance < 50 {
			return errors.New("insufficient funds")
		}
		return conn.Tx(ctx, func(tx redisgo.Tx) error {
			tx.Send(redisgo.Cmd("DECRBY", "balance:a", 50))
			tx.Send(redisgo.Cmd("INCRBY", "balance:b", 50))
			return nil // commits
		})
	}
	for range 10 {
		err := client.Watch(ctx, []string{"balance:a"}, transfer)
		if errors.Is(err, redisgo.ErrTxAborted) {
			continue
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Fatal("too much contention")
}

// A command that changes the state of its connection, such as SELECT,
// needs a connection held for more than one command. The connection is
// closed, not pooled, on return.
func ExampleClient_WithConn() {
	err := client.WithConn(ctx, func(conn *redisgo.Conn) error {
		if err := conn.Exec(ctx, redisgo.Cmd("SELECT", 1)); err != nil {
			return err
		}
		return conn.Exec(ctx, redisgo.Cmd("SET", "key", "value"))
	})
	if err != nil {
		log.Fatal(err)
	}
}

func ExampleClient_ScanKeys() {
	for key, err := range client.ScanKeys(ctx, redisgo.WithMatch("session:*"), redisgo.WithCount(200)) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(key)
	}
}

// ScanPage reads one page from a cursor kept across calls, such as for a
// paginated API.
func ExampleClient_ScanPage() {
	var cursor uint64 // from the previous page; 0 for the first
	next, keys, err := client.ScanPage(ctx, redisgo.Cmd("SCAN", cursor, "MATCH", "session:*", "COUNT", 100))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(keys, next) // next is 0 after the last page
}

func ExampleClient_Subscribe() {
	sub, err := client.Subscribe(ctx, "events", "alerts")
	if err != nil {
		log.Fatal(err)
	}
	defer sub.Close()
	for {
		msg, err := sub.Receive(ctx) // until ctx ends, or Close from another goroutine
		if err != nil {
			log.Println("subscription ended:", err)
			return
		}
		fmt.Println(msg.Channel, msg.Payload)
	}
}

// A consumer that subscribes again when its Subscription ends, until ctx
// does. Redis does not keep messages published in between.
func ExampleClient_Subscribe_reconnect() {
	for ctx.Err() == nil {
		sub, err := client.Subscribe(ctx, "events")
		if err != nil {
			log.Println("subscribe:", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for {
			msg, err := sub.Receive(ctx)
			if err != nil {
				log.Println("subscription ended:", err)
				break
			}
			fmt.Println(msg.Channel, msg.Payload)
		}
		sub.Close()
	}
}

// An idle poll that times out leaves the Subscription usable. If it times
// out in the middle of a message, the next Receive reports ErrClosed and
// the loop ends.
func ExampleSubscription_Receive_poll() {
	sub, err := client.Subscribe(ctx, "events")
	if err != nil {
		log.Fatal(err)
	}
	defer sub.Close()
	for {
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		msg, err := sub.Receive(pctx)
		cancel()
		switch {
		case err == nil:
			fmt.Println(msg.Payload)
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			fmt.Println("no message in the last second")
		default:
			log.Println("subscription ended:", err)
			return
		}
	}
}

// A Subscription changes what it listens to while it receives.
func ExampleSubscription_PSubscribe() {
	sub, err := client.Subscribe(ctx, "events")
	if err != nil {
		log.Fatal(err)
	}
	defer sub.Close()
	if err := sub.PSubscribe(ctx, "orders:*"); err != nil {
		log.Fatal(err)
	}
	if err := sub.Unsubscribe(ctx, "events"); err != nil {
		log.Fatal(err)
	}
	msg, err := sub.Receive(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(msg.Pattern, msg.Channel, msg.Payload)
}

// ReceiveReply reads a payload in place, without the copy of Receive.
func ExampleSubscription_ReceiveReply() {
	sub, err := client.Subscribe(ctx, "events")
	if err != nil {
		log.Fatal(err)
	}
	defer sub.Close()
	var event struct{ ID int }
	err = sub.ReceiveReply(ctx, func(r *redisgo.Reply) error {
		msg, err := r.Array() // "message", channel, payload
		if err != nil {
			return err
		}
		payload, err := msg[2].RawBytes()
		if err != nil {
			return err
		}
		return json.Unmarshal(payload, &event)
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(event.ID)
}

func ExampleClient_Monitor() {
	for line, err := range client.Monitor(ctx) {
		if err != nil {
			log.Println("monitor ended:", err)
			return
		}
		fmt.Println(line)
	}
}

// Conn.Watch watches keys on a connection that the caller keeps, which
// Client.Dial opens.
func ExampleConn_Watch() {
	conn, err := client.Dial(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	err = conn.Watch(ctx, []string{"counter"}, func(conn *redisgo.Conn) error {
		n, err := conn.Int64(ctx, redisgo.Cmd("GET", "counter"))
		if err != nil && !errors.Is(err, redisgo.ErrNil) {
			return err
		}
		return conn.Tx(ctx, func(tx redisgo.Tx) error {
			tx.Send(redisgo.Cmd("SET", "counter", n*2))
			return nil
		})
	})
	if err != nil && !errors.Is(err, redisgo.ErrTxAborted) {
		log.Fatal(err)
	}
}

func ExampleScript() {
	unlock := redisgo.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
end
return 0`)

	released, err := client.Bool(ctx, unlock.Cmd([]string{"lock:order:42"}, "owner"))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(released)
}

func ExampleRedisError() {
	// As client.Int64(ctx, redisgo.Cmd("INCR", "a-list")) returns it.
	var err error = redisgo.RedisError("WRONGTYPE Operation against a key holding the wrong kind of value")

	var re redisgo.RedisError
	if errors.As(err, &re) && re.Code() == "WRONGTYPE" {
		fmt.Println("the key holds another type")
	}
	// Output: the key holds another type
}
