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

// The examples that need a Redis server are compiled but not run. Those of a
// method use a Client opened as in the package example.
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

	if err := client.Exec(ctx, "SET", "greeting", "hello", "EX", 60); err != nil {
		log.Fatal(err)
	}
	val, err := client.String(ctx, "GET", "greeting")
	switch {
	case errors.Is(err, redisgo.ErrNil):
		fmt.Println("key not found")
	case err != nil:
		log.Fatal(err)
	default:
		fmt.Println(val)
	}
}

// A time.Duration is sent in the unit that the command takes, which the
// caller names: seconds for EX and for the timeout of BLPOP, milliseconds for
// PEXPIRE.
func ExampleSeconds() {
	ttl, timeout := 90*time.Second, 1500*time.Millisecond

	if err := client.Exec(ctx, "SET", "session:1", "token", "EX", redisgo.Seconds(ttl)); err != nil {
		log.Fatal(err) // sent EX 90
	}
	if err := client.Exec(ctx, "PEXPIRE", "session:1", redisgo.Milliseconds(ttl)); err != nil {
		log.Fatal(err) // sent 90000
	}
	kv, err := client.Strings(ctx, "BLPOP", "queue", redisgo.Seconds(timeout)) // sent 1.5
	if errors.Is(err, redisgo.ErrNil) {
		return // nothing was pushed in time
	}
	fmt.Println(kv, err)
}

// A command that changes the state of its connection, such as SELECT, needs
// one that is held for more than one command: each call of a Client may run
// on another.
func ExampleClient_WithConn() {
	err := client.WithConn(ctx, func(conn *redisgo.Conn) error {
		if err := conn.Exec(ctx, "SELECT", 1); err != nil {
			return err
		}
		return conn.Exec(ctx, "SET", "key", "value")
	})
	if err != nil {
		log.Fatal(err)
	}
}

// A hot path that reads many values can reuse one buffer instead of allocating
// a string per call.
func ExampleClient_AppendBytes() {
	var buf []byte
	for _, key := range []string{"k1", "k2", "k3"} {
		var err error
		buf, err = client.AppendBytes(ctx, buf[:0], "GET", key)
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

// A blocking command needs no setup: it waits past the read timeout of the
// connection, here until a job comes or ctx ends.
func ExampleClient_Strings_blocking() {
	for {
		kv, err := client.Strings(ctx, "BLPOP", "queue", 0)
		if err != nil {
			log.Println("worker stopped:", err)
			return
		}
		fmt.Println("job", kv[1], "from", kv[0])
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
	err := client.Pipeline(ctx, func(p *redisgo.Pipeline) error {
		p.Send("SET", "k", "v")
		p.Send("INCR", "hits")
		p.Send("EXPIRE", "hits", 60)

		if err := p.Skip(1); err != nil { // the reply of SET
			return err
		}
		var err error
		hits, err = p.RecvInt64()
		return err // the reply of EXPIRE is drained on return
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(hits)
}

func ExampleClient_Tx() {
	var a, b int64
	err := client.Tx(ctx, func(tx *redisgo.Tx) error {
		tx.Send("DECRBY", "balance:a", 50)
		tx.Send("INCRBY", "balance:b", 50)
		return tx.ExecScan(&a, &b)
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(a, b)
}

// Watch fails with ErrTxAborted when a watched key changed before the
// transaction ran, in which case the whole of it is tried again.
func ExampleClient_Watch() {
	transfer := func(conn *redisgo.Conn) error {
		balance, err := conn.Int64(ctx, "GET", "balance:a")
		if err != nil {
			return err
		}
		if balance < 50 {
			return errors.New("insufficient funds")
		}
		return conn.Tx(ctx, func(tx *redisgo.Tx) error {
			tx.Send("DECRBY", "balance:a", 50)
			tx.Send("INCRBY", "balance:b", 50)
			return nil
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

func ExampleClient_ScanKeys() {
	for key, err := range client.ScanKeys(ctx, redisgo.WithMatch("session:*"), redisgo.WithCount(200)) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(key)
	}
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
// does. Redis does not keep the messages published in between.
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

// An idle poll that times out leaves the Subscription usable. If it times out
// mid-frame, the next Receive reports ErrClosed and the loop ends.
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
			fmt.Println("no complete message in the last second")
		default:
			log.Println("subscription ended:", err)
			return
		}
	}
}

func ExampleScript() {
	unlock := redisgo.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
end
return 0`)

	var released bool
	err := client.Scan(ctx, unlock.Cmd([]string{"lock:order:42"}, "owner"), &released)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(released)
}

func ExampleRedisError() {
	// As returned by client.Int64(ctx, "INCR", "a-list").
	var err error = redisgo.RedisError("WRONGTYPE Operation against a key holding the wrong kind of value")

	var re redisgo.RedisError
	if errors.As(err, &re) && re.Code() == "WRONGTYPE" {
		fmt.Println("the key holds another type")
	}
	// Output: the key holds another type
}
