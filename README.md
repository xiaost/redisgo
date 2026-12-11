# redisgo

[![Go Reference](https://pkg.go.dev/badge/github.com/xiaost/redisgo.svg)](https://pkg.go.dev/github.com/xiaost/redisgo)

A high-performance, zero-dependency Redis client for Go, inspired by [redigo](https://github.com/gomodule/redigo), with safe defaults, zero-allocation hot paths, and scoped zero-copy access.

```sh
go get github.com/xiaost/redisgo
```

It talks RESP2 to a single Redis server.
Redis Cluster, Sentinel, RESP3, and client-side caching are not supported.
See [Benchmarks](#benchmarks) for how it compares to other clients.

## Quick Start

```go
package main

import (
    "context"
    "errors"
    "log"
    "time"

    "github.com/xiaost/redisgo"
)

func main() {
    client, err := redisgo.Open("127.0.0.1:6379",
        redisgo.WithPassword("secret"), // optional
        redisgo.WithTimeout(5*time.Second),
        redisgo.WithMaxActive(100),
    )
    if err != nil {
        log.Fatal(err)
    }
    defer client.Close()

    ctx := context.Background()

    if err := client.Exec(ctx, "SET", "greeting", "hello"); err != nil {
        log.Fatal(err)
    }

    val, err := client.String(ctx, "GET", "greeting")
    if errors.Is(err, redisgo.ErrNil) {
        log.Println("key not found")
    } else if err != nil {
        log.Fatal(err)
    } else {
        log.Println("greeting:", val)
    }
}
```

Or connect from a URL (`redis://`, `rediss://`, `unix://`):

```go
client, err := redisgo.OpenURL("redis://user:pass@127.0.0.1:6379/1",
    redisgo.WithTimeout(5*time.Second),
    redisgo.WithMaxActive(100),
)
if err != nil {
    log.Fatal(err)
}
defer client.Close()
```

For a standalone connection (not safe for concurrent use), call `redisgo.Dial(ctx, addr, opts...)`, `redisgo.DialURL(ctx, url, opts...)`, or `client.Dial(ctx, opts...)`.

The defaults suit most services:
30s read and write timeouts, up to 16 idle connections,
and a connection unused for over 5 minutes replaced instead of reused.
See [Connection Pool](#connection-pool) to tune them.

Options are stratified by scope at compile time (`ConnOption ⊂ DialOption ⊂ Option`), so shared options like `WithTimeout` work everywhere while `NewConn` rejects dial/pool-only options like `WithPassword` or `WithMaxActive` at compile time.

## Common Commands

`Client` and `Conn` share identical command signatures (all taking `ctx context.Context` first):

```go
// SET NX -> true on "+OK", false on nil
locked, err := client.OK(ctx, "SET", "lock:order:42", "owner", "NX", "EX", 30)

// Int / Int64 / Float64 / Bool parse both RESP integers and bulk strings (0 allocs)
n, err := client.Int64(ctx, "INCR", "hits")
cached, err := client.Int64(ctx, "GET", "hits")
score, err := client.Float64(ctx, "ZSCORE", "rank", "u1")
exists, err := client.Bool(ctx, "EXISTS", "greeting")

// Safe copied bytes, or 0-alloc append into a reused buffer
raw, err := client.Bytes(ctx, "GET", "blob")
buf := make([]byte, 0, 256)
buf, err = client.AppendBytes(ctx, buf[:0], "GET", "blob")
```

The typed getters return values you own and are the default choice.
`AppendBytes`, and [`WithReply`](#scoped-zero-copy-with-withreply) below, are for hot paths where the allocation of the result matters.

### Batch Arguments, Slices & Maps

Slices (`[]string`, `[][]byte`, `[]bool`, `[]int`, `[]int32`, `[]int64`, `[]uint32`, `[]uint64`, `[]float32`, `[]float64`, `[]any`), maps (`map[string]string`, `map[string][]byte`, `map[string]int`, `map[string]int64`, `map[string]float64`, `map[string]any`), and `bool` (`"1"`/`"0"`) are encoded directly with zero argument heap escapes:

```go
added, err := client.Int64(ctx, "SADD", "online:users", []int64{101, 102, 103})
members, err := client.Strings(ctx, "SMEMBERS", "online:users")

err = client.Exec(ctx, "HSET", "user:1", map[string]any{
    "name":   "alice",
    "age":    30,
    "active": true,
    "seen":   time.Now().Unix(),
})
user, err := client.StringMap(ctx, "HGETALL", "user:1")
```

A `time.Duration` does not say which unit a command takes, so it is not an argument by itself.
`Seconds` and `Milliseconds` send it in the unit you name:

```go
ttl := 90 * time.Second
err = client.Exec(ctx, "SET", "session:1", token, "EX", redisgo.Seconds(ttl)) // EX 90
err = client.Exec(ctx, "PEXPIRE", "session:1", redisgo.Milliseconds(ttl))      // 90000

timeout := 1500 * time.Millisecond
job, err := client.Strings(ctx, "BLPOP", "queue", redisgo.Seconds(timeout)) // 1.5
```

What Redis would take for another time than you wrote is an error instead of a command:

- where `redisgo` knows how the command reads it, which is in the commands that set an expiry, that block, and that take the idle time of a stream entry:
  - the wrong unit, as in `"PX", redisgo.Seconds(ttl)` or `BLPOP` with `Milliseconds`;
  - a fraction of a second for `EXPIRE` and `EX`, which take whole seconds: use `PEXPIRE` and `PX` (a timeout may have one);
  - a duration for a Unix time, as in `EXPIREAT` and `EXAT`: pass `t.Unix()`;
  - a timeout of zero, which blocks forever for Redis: pass the number `0` to say so;
- a duration that is not a whole number of milliseconds, among them `redisgo.Seconds(90)`, which is 90 nanoseconds;
- the zero `redisgo.Duration`, which neither function made;
- a `Duration` in a map, which has no order: its place among the arguments tells how it is read.

A number is sent as it is: `"EX", 90` is 90 seconds.

A map is sent as each key before its value.
A multi-entry map is accepted only for complete field/value pairs in `HSET`/`HMSET`, key/value pairs in `MSET`/`MSETNX`, or complete pairs within the count in `HSETEX`/`MSETEX`.
Start the map at a field or key, never at its value.
For any other command or position, pass ordered arguments in a `[]any`, for example `[]any{"COUNT", 1, "BLOCK", 250}` for `XREAD`.
A single-entry map has a defined order and can still supply an option and its value.
`ZADD` takes each score before its member, so it refuses a map: pass `[]any{1.5, "alice"}`.

Any other named type is unsupported: convert it, as in `int64(id)`.
That includes the types that mean one thing in one command and another in the next:
of a `time.Time`, pass `t.Unix()`, `t.UnixMilli()`, or `t.Format(layout)`;
of a `net.IP`, pass `ip.String()` or `[]byte(ip)`.
An unsupported argument fails before anything is sent, with an error that names it and says what to pass,
such as `redisgo: invalid argument: args[2] (time.Duration): no unit: pass Seconds(d) or Milliseconds(d)`.

### Unpacking Replies with `Scan` & `Optional[T]`

Use `Scan` with `Cmd(...)` to unpack heterogeneous replies (`HMGET`, `MGET`, `BLPOP`) or typed collections (`SMEMBERS`, `HGETALL`, `SMISMEMBER`, `ZMSCORE`) directly with zero intermediate `Reply` allocations. Use `Optional[T]` to distinguish missing (`nil`) elements from zero values without per-element heap allocations:

```go
var (
    name string
    age  int
    nick redisgo.Optional[string]
)
err := client.Scan(ctx,
    redisgo.Cmd("HMGET", "user:1", "name", "age", "nick"),
    &name, &age, &nick,
)

// Single-collection Scan unpacks top-level arrays directly:
var scores []redisgo.Optional[float64]
err = client.Scan(ctx, redisgo.Cmd("ZMSCORE", "rank", "u1", "missing"), &scores)

var hits []bool
err = client.Scan(ctx, redisgo.Cmd("SMISMEMBER", "online:users", 101, 999), &hits)
```

Pass `nil` to skip a positional element (`&name, nil, &nick`), or omit trailing destinations.
Both forms still return the first Redis error in the skipped elements, including nested arrays.

A flat field/value or member/score reply unpacks into a map, or into a slice of pairs that keeps the order of the reply:

```go
// A map is convenient for lookups ...
var user map[string]string
err = client.Scan(ctx, redisgo.Cmd("HGETALL", "user:1"), &user)

// ... a slice of pairs keeps the order, which a sorted set needs.
var top []redisgo.ZMember
err = client.Scan(ctx, redisgo.Cmd("ZRANGE", "rank", 0, 9, "REV", "WITHSCORES"), &top)

var fields []redisgo.FieldValue
err = client.Scan(ctx, redisgo.Cmd("HGETALL", "user:1"), &fields)
```

A `Scan` that fails on a destination names it,
such as `redisgo: type mismatch: dest[1] (*int64): got an array`.
`Client.Scan` and `Conn.Scan` return `ErrInvalidArgType` for an unsupported destination type or a typed nil pointer before sending the command, including a script invocation.
Errors that depend on the reply, such as a shape mismatch or a number that does not parse, do not undo a write.
`Pipeline.RecvScan` reads the reply to a command already queued; it cannot prevent that command from running.

### Scoped Zero-Copy with `WithReply`

For zero-copy decoding (e.g., `json.Unmarshal`, `proto.Unmarshal`) or polymorphic replies, use `WithReply` and `r.RawBytes()`. The read buffer is automatically reclaimed when the callback returns — no manual `Free()` required:

```go
var profile Profile
err := client.WithReply(ctx, redisgo.Cmd("GET", "user:1:json"), func(r *redisgo.Reply) error {
    raw, err := r.RawBytes() // valid only inside this callback
    if err != nil {
        return err
    }
    return json.Unmarshal(raw, &profile)
})
```

Top-level RESP errors (`-ERR ...`) are returned immediately as `RedisError` without invoking the callback; `nil` replies enter the callback so you can inspect `r.IsNil()`.

## Pipelining & Transactions

### Pipelining

`Client.Pipeline` borrows a connection, buffers commands with sticky error handling, automatically drains unread replies on `return nil` (and safely salvages healthy connections on non-fatal errors after flush with ≤ 64 unread replies), and returns the connection to the pool:

```go
var count int64
var ok bool
err := client.Pipeline(ctx, func(p *redisgo.Pipeline) error {
    p.Send("SET", "k", "v")
    p.Send("INCR", "n")
    p.Send("EXPIRE", "n", 60)

    if err := p.Skip(1); err != nil {
        return err
    }
    var err error
    if count, err = p.RecvInt64(); err != nil {
        return err
    }
    ok, err = p.RecvBool()
    return err
})
```

Fire-and-forget pipelines only need `Send` — unread replies are drained on return, surfacing the first `RedisError` if any:

```go
err := client.Pipeline(ctx, func(p *redisgo.Pipeline) error {
    p.Send("SET", "a", 1)
    p.Send("SET", "b", 2)
    p.Send("EXPIRE", "a", 60)
    return nil
})
```

### Transactions (`Tx` & `Watch`)

`Client.Tx` and `Conn.Tx` manage `MULTI`/`EXEC` with sticky error handling and automatic `QUEUED` draining.
Before sending any queued command, the helper waits for Redis to confirm `MULTI`.
A successful transaction therefore takes at least two round trips, but a server that denies `MULTI` cannot execute the writes outside the transaction.
If the callback returns an error or a `Send` is refused before commit, the helper drops the buffered commands or aborts the open transaction.
An error returned by the callback after an explicit `Exec`, `ExecScan`, or `ExecReply` cannot undo the commit.
Once `EXEC` runs, Redis has no rollback: a command that fails then, such as an `INCR` of a list, leaves the others in effect, and `Exec` and `ExecScan` return its error.

```go
var balA, balB int64
err := client.Tx(ctx, func(tx *redisgo.Tx) error {
    tx.Send("DECRBY", "balance:a", 50)
    tx.Send("INCRBY", "balance:b", 50)
    return tx.ExecScan(&balA, &balB)
})
```

For optimistic locking, use `Client.Watch` (automatically runs `UNWATCH` if the callback returns early without committing, and returns `ErrTxAborted` when a watched key changed):

```go
err := client.Watch(ctx, []string{"balance:a"}, func(c *redisgo.Conn) error {
    bal, err := c.Int64(ctx, "GET", "balance:a")
    if err != nil {
        return err
    }
    if bal < 50 {
        return ErrInsufficientFunds // auto-UNWATCH keeps conn pooled
    }
    return c.Tx(ctx, func(tx *redisgo.Tx) error {
        tx.Send("DECRBY", "balance:a", 50)
        tx.Send("INCRBY", "balance:b", 50)
        return tx.Exec() // returns redisgo.ErrTxAborted on conflict
    })
})
```

Run `Watch` again when it fails with `ErrTxAborted`:

```go
for range 10 {
    err := client.Watch(ctx, keys, transfer)
    if !errors.Is(err, redisgo.ErrTxAborted) {
        return err
    }
}
return errors.New("transfer: too much contention")
```

## Scanning Keys, Sets, Hashes & Sorted Sets

Iterate cleanly with Go range-over-func; `Client` iterators release their connection between pages so you can run other commands inside the loop without deadlocking:

```go
for key, err := range client.ScanKeys(ctx, redisgo.WithMatch("session:*"), redisgo.WithCount(200)) {
    if err != nil {
        log.Fatal(err)
    }
    ttl, err := client.Int64(ctx, "TTL", key)
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("%s ttl=%d", key, ttl)
}

for fv, err := range client.HScan(ctx, "user:1", redisgo.WithCount(100)) {
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("%s=%s", fv.Field, fv.Value)
}

for zm, err := range client.ZScan(ctx, "rank") {
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("%s=%.2f", zm.Member, zm.Score)
}
```

Use `SScan` for sets and `ScanPage(ctx, "SCAN", cursor, ...)` for stateless single-page pagination.

## Lua Scripts

`Script.Cmd` uses `EVAL` to run the script once, even on a server with an empty script cache.
For large scripts, `LoadScript` and `Script.CmdSHA` let you send just the digest with `EVALSHA`.
Neither path retries: a script can write and then return the same `NOSCRIPT` error as a cache miss.

```go
var unlockScript = redisgo.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
end
return 0`)

var released bool
err := client.Scan(ctx, unlockScript.Cmd([]string{"lock:order:42"}, "owner"), &released)
```

In pipelines, use `p.SendEvalSHA(sc, keys, args...)` or `p.SendEval(sc, keys, args...)` (call `client.LoadScript(ctx, sc)` beforehand if using `SendEvalSHA`).

## Pub/Sub

`Client.Subscribe` and `Client.PSubscribe` open a dedicated connection, which does not count toward `WithMaxActive`,
and return once Redis confirmed the subscription, so messages published from then on are received:

```go
sub, err := client.Subscribe(ctx, "events", "alerts")
if err != nil {
    log.Fatal(err)
}
defer sub.Close()

for {
    msg, err := sub.Receive(ctx)
    if err != nil {
        log.Println("subscription ended:", err)
        break
    }
    log.Println(msg.Channel, msg.Payload)
}
```

The context of `Subscribe` bounds connecting and subscribing only.
The context of `Receive` bounds the entire read, even with `WithReadTimeout(0)`.
If it ends while waiting for the first byte, `Receive` returns `ctx.Err()` and the subscription stays usable on connections that support read deadlines.
If it interrupts an incomplete frame, `Receive` closes the connection and returns `ctx.Err()`; the next call returns an error matching `ErrClosed`.
A complete message can still be returned if it races with cancellation.
`sub.Close()` from another goroutine, or `client.Close()`, ends a blocked `Receive` with `ErrClosed`.
Any other error ends the `Subscription`: subscribe again to resume.

`Receive` copies each message.
To read payloads in place without a copy, or to change what a connection is subscribed to,
drive a dedicated connection with `Send` and `RecvReply` instead:

```go
conn, err := client.Dial(ctx)
if err != nil {
    log.Fatal(err)
}
defer conn.Close()

if err := conn.Send(ctx, "SUBSCRIBE", "events"); err != nil {
    log.Fatal(err)
}
for {
    err := conn.RecvReply(ctx, func(r *redisgo.Reply) error {
        // A push such as ["subscribe", channel, count] or ["message", channel, payload],
        // valid only inside this callback.
        aa, err := r.Array()
        if err != nil {
            return err
        }
        kind, _ := aa[0].RawBytes()
        log.Printf("push: %s", kind)
        return nil
    })
    if err != nil {
        break
    }
}
```

After the first subscription change or `MONITOR`, use `RecvReply` until `Pending()` is zero before sending another command.
The first push command can follow ordinary commands already sent; their replies arrive first.
A multi-channel subscription counts as one pending command until its last confirmation, and an unsolicited message never completes a pending `PING`.
After `MONITOR` replies `+OK`, the connection is a dedicated read-only stream: use `RecvReply` to read it and `Close` to leave it.
`SUNSUBSCRIBE` is refused while shard subscriptions are active because a slot move sends the same notification;
to keep some channels, confirm their subscriptions on a new connection before closing the old one.

## Timeouts & Blocking Commands

`WithReadTimeout` and `WithWriteTimeout` (30s by default) bound each reply and each write,
and a context deadline bounds the whole call, the wait for a pooled connection included.
Whichever comes first applies.

A blocking command adds its own timeout to the read timeout, or removes the read timeout if it blocks forever, so it needs no setup:

```go
kv, err := client.Strings(ctx, "BLPOP", "queue", 60)
if errors.Is(err, redisgo.ErrNil) {
    return nil // nothing was pushed within 60s
}
if err != nil {
    return err
}
log.Println("popped", kv[1], "from", kv[0])
```

That covers `BLPOP`, `BRPOP`, `BLMOVE`, `BLMOVEM`, `BRPOPLPUSH`, `BLMPOP`, `BZPOPMIN`, `BZPOPMAX`, `BZMPOP`, `BZMOVE`, `XREAD` and `XREADGROUP` with `BLOCK`, `WAIT`, and `WAITAOF`.
`WAIT` and `WAITAOF` only cover writes on the same connection.
Send the write and the wait in one `WithConn` or `Pipeline`; a standalone `Client` call returns `ErrSessionCommand`.
For anything else that takes longer than the read timeout, use a connection from `client.Dial(ctx, redisgo.WithReadTimeout(d))`.

Canceling a context ends the wait for a connection, for the reply to a blocking command, and for a message in `Subscription.Receive` or `Conn.RecvReply`.
`client.Close()` ends the wait of blocking commands as well, with `ErrClosed`.
A `Conn` interrupted while it waits for a reply is closed, and returns `ErrClosed` with the reason from then on.
Other I/O in progress runs to its timeout.
If a timeout or cancellation interrupts a command after it was sent, Redis may still have run it.

## Connection Pool

| Option | Default | Purpose |
| :--- | :--- | :--- |
| `WithMaxIdle(n)` | `16` | Idle connections kept for reuse; set it near peak concurrency to avoid redialing |
| `WithMaxActive(n)` | unlimited | Total connections; at the limit, calls wait for one until their context ends |
| `WithMaxIdleTime(d)` | `5m` | Replaces a connection unused for over `d` instead of reusing it; `0` disables it |
| `WithMaxConnTime(d)` | off | Maximum lifetime of a connection |
| `WithHealthCheck(d)` | off | `PING`s a connection unused for `d` before reusing it, at the cost of a round trip |

`WithMaxIdleTime` keeps the pool from reusing a connection that a server or proxy closed for being idle,
as long as `d` is below their idle timeout;
add `WithHealthCheck` only to also catch connections broken by a restart or failover.

`client.Stats()` reports the pool at a glance:

```go
st := client.Stats()
log.Printf("%+v", st)
// Open, InUse, Idle: connections right now
// Dials, WaitCount, WaitDuration: totals since Open
// MaxIdleClosed, MaxIdleTimeClosed, MaxConnTimeClosed: connections closed by those limits
```

`Dials` and `MaxIdleClosed` growing together mean `WithMaxIdle` is below peak concurrency, so connections are redialed instead of reused.
A growing `WaitCount` means calls queue at the `WithMaxActive` limit.

### Commands for One Connection

Each `Client` call may run on another pooled connection, so a command that changes the state of its connection would do nothing for the next call.
A method that runs one command refuses it with `ErrSessionCommand`, which names what to use instead:

```go
err = client.Exec(ctx, "SELECT", 1)
// redisgo: command changes one pooled connection only: SELECT: use WithDB or WithConn

// For every connection of the Client:
client, err = redisgo.Open("127.0.0.1:6379", redisgo.WithDB(1))

// For a few commands, on one connection:
err = client.WithConn(ctx, func(conn *redisgo.Conn) error {
    if err := conn.Exec(ctx, "SELECT", 1); err != nil {
        return err
    }
    return conn.Exec(ctx, "SET", "key", "value")
})
```

That goes for `SELECT`, `AUTH`, `HELLO` with `AUTH` or `SETNAME`, `RESET`, `CLIENT SETNAME`, `MULTI` (use `Tx`), `WATCH` (use `Watch`), and the like.
Use `WithConn` to run commands such as `SELECT` and `AUTH` on one connection.
Use the same `WithConn` or `Pipeline` for `HIMPORT PREPARE` and `HIMPORT SET`: the fieldset belongs to the connection that prepared it.
`Tx` manages `MULTI`, `EXEC`, and `DISCARD` itself; `Tx.Send` refuses these commands and `RESET`.
Use `Client.Watch` to watch keys before entering the transaction.
A connection that a callback leaves changed is closed instead of pooled.

Do not keep the `Conn` after the callback returns: the pool may lend it to another caller.
Use `client.Dial` for a connection to keep.
When `WithConn` or `Watch` drains a `Conn.Pipeline` on return, the pipeline's context still applies.
In Pub/Sub or `MONITOR` mode, read command replies with `RecvReply` before returning;
otherwise the callback helper returns `ErrPending` and closes the connection without flushing buffered commands.

## Performance & Zero-Copy Guide

Reach for the scoped zero-copy APIs where a profile shows the allocation or the copy of a getter;
the table says what each call costs.

| API | Read Buffer | Allocation & Safety |
| :--- | :--- | :--- |
| `Exec`, `Run`, `OK`, `Int`, `Int64`, `Float64`, `Bool` | Reused (≤ 64 KB) | **0 allocs/op** on valid replies; safe on both `Client` and `Conn` |
| `AppendBytes`, `Pipeline.RecvAppendBytes` | Reused (≤ 64 KB) | **0 allocs/op** when appending into a reused `dst[:0]` buffer |
| `WithReply`, `RecvReply`, `Pipeline.RecvReply`, `Tx.ExecReply` + `RawBytes()` | Reused (scoped) | **0 allocs/op** zero-copy slice valid only inside the callback; no `Free()` |
| `Bytes`, `BytesSlice`, `String`, `Strings`, `StringMap`, `*Scan` iterators | Reused (≤ 64 KB) | Safe owned copies; collections pack small elements (≤ 2 KB) into ≤ 4 KB chunks (`+OK`/`+PONG`/`+QUEUED` and ≤ 1 B strings allocate 0) |
| `Scan`, `Pipeline.RecvScan`, `Tx.ExecScan` | Reused (≤ 64 KB) | **0 allocs/op** for numeric, `bool`, `Optional[T]`, and reused `*[]byte`; packs `*string` / `*[][]byte` into ≤ 4 KB chunks |
| `Pipeline`, `Tx` | Reused (in-place compact) | **0 allocs/op** for batching, draining, numeric `Recv*`, and `ExecScan` |
| `Subscription.Receive` | Reused | Safe owned copy of each message (1 alloc for the payload, 1 more for the channel with `PSubscribe`); `Conn.RecvReply` reads it in place |

Large commands (> 64 KB) stream through a pooled 64 KB chunk buffer without growing per-connection write buffers, and deep pipelines compact unread bytes in-place so replies straddling the read buffer boundary do not trigger buffer reallocations.

## Error Handling & Notes

- **Nil replies**: Redis replies nil (`$-1`, `*-1`) for what is not there and for what a command did not do, such as a `SET` with `NX` that did not set or a `BLPOP` that timed out.
  Every method that runs one command returns `ErrNil` for it, `Exec` and `Run` included, but those that have a way to say it: `OK` returns `(false, nil)`, `Scan` into `*Optional[T]` sets `Valid: false`, `WithReply` passes it to the callback, where `IsNil` tells, and `Tx.Exec*` returns `ErrTxAborted` on a nil `EXEC` array.
  `ErrNil` does not mean a write failed: `SET key value GET` sets a missing key and returns nil for its old value.
  `Exec` and `Run` accept nil replies from Lua scripts and Redis functions, including Lua `false` in RESP2.
  A nil reply among those a `Pipeline` drains or skips is not an error either.
- **Server errors**: Redis `-ERR` replies return comparable `RedisError` (`string`). Inspect error codes with zero allocations:
  ```go
  var re redisgo.RedisError
  if errors.As(err, &re) && re.Code() == "WRONGTYPE" {
      // handle wrong key type
  }
  ```
- **Invalid arguments & type mismatches**: `ErrInvalidArgType` and `ErrTypeMismatch` carry what went wrong (`args[2] (main.UserID): unsupported type: pass int64(v)`, `dest[1] (*int64): got an array`); match them with `errors.Is`.
  A value that does not parse as its `Scan` destination fails with an error that names the destination and wraps the `*strconv.NumError`; find that with `errors.As`.
- **Context deadlines & cancellation**: see [Timeouts & Blocking Commands](#timeouts--blocking-commands).
- **Commands for one connection**: `SELECT`, `AUTH`, `MULTI`, `WATCH`, and the like fail with `ErrSessionCommand` in a `Client` method that runs one command; see [Commands for One Connection](#commands-for-one-connection).
- **Safe `Close()`**: Both `Client.Close()` and `Conn.Close()` are idempotent (returning `nil` on repeated calls), and `Conn.Close()` never flushes unsent buffered commands.
  A `Conn` that a fatal error closed returns that error once, and `ErrClosed` with it as the reason from then on.
- **Observability & Health Check**: Call `client.Stats()` and `client.Ping(ctx)`; see [Connection Pool](#connection-pool).
- **Protocol limits**: Bulk strings and arrays larger than 512 MB (`proto-max-bulk-len`) and array nesting deeper than 64 levels are rejected with `ErrProtocol`.

## Benchmarks

The snapshot published at `214a5e4` compares `redisgo` against [redigo](https://github.com/gomodule/redigo) (`v1.9.3`), [go-redis/v9](https://github.com/redis/go-redis) (`v9.24.1`), and [rueidis](https://github.com/redis/rueidis) (`v1.0.80`, `DisableCache: true`).
It uses a zero-allocation, full-duplex in-memory RESP2/RESP3 `net.Conn` with a 100 MiB GC ballast (`go1.26.11`, Apple M5 Max, `GOMAXPROCS=18`, median of 3 runs):

| Scenario | `redisgo` | `redigo` | `go-redis/v9` | `rueidis` |
| :--- | ---: | ---: | ---: | ---: |
| `Set` (`SET k v EX 60`) | **152.4 ns** (0) | 230.0 ns (2) | 469.5 ns (4) | 246.6 ns (0) |
| `GetString` (100 B) | **129.0 ns** (1) | 219.3 ns (5) | 423.8 ns (3) | 224.7 ns (1) |
| `GetString` (`AppendBytes`) | **119.4 ns** (0) | — | — | — |
| `GetLarge16KB` (copy) | 926.9 ns (1) | **837.9 ns** (4)\* | 1,133 ns (3) | 1,059 ns (1) |
| `GetLarge16KB` (`WithReply`) | **280.1 ns** (0) | — | — | — |
| `HMGetScan` (4 fields) | **268.8 ns** (1) | 474.2 ns (18) | 808.0 ns (17) | 401.7 ns (5) |
| `Pipeline10` (10× `SET`) | **817.8 ns** (0) | 1,068 ns (11) | 2,026 ns (51) | 1,268 ns (3) |
| `Tx` (2× `INCR`) | **343.5 ns** (0) | 436.6 ns (10) | 937.2 ns (22) | 584.0 ns (8) |
| `ParallelGet` (18 goroutines) | **309.0 ns** (1) | 605.6 ns (5) | 809.2 ns (3) | 326.6 ns (1) |

*Cells show median latency (`ns/op`) with `(allocs/op)` in parentheses; bold marks the fastest result per row.*
The historical `Tx` row predates the separate `MULTI` confirmation described above.

- **Zero-alloc escape hatches**: `redisgo` also reaches **130.2 ns** (0) on `GetString` (`WithReply`), **431.6 ns** (0) on `GetLarge16KB` (`AppendBytes`), and **303.1 ns** (0) on `ParallelGet` (`WithReply`).
- **Large-payload I/O (`GetLarge16KB`\*)**: `redigo` issues `3.00 reads/op` (bypassing its 4 KB `bufio.Reader`) vs. `1.00 reads/op` for the others. Over real loopback TCP (`MOCK_TCP=1`), `redisgo-bytes` (**16.1 µs**) beats `redigo` (`16.4 µs`), `go-redis` (`17.7 µs`), and `rueidis` (`18.5 µs`).
- **Concurrent TCP (`ParallelGet`)**: Over loopback TCP (`MOCK_TCP=1`), `rueidis`'s auto-pipelining coalesces calls (`0.32 reads/op`) to **3.95 µs** vs. `9.44 µs` for pooled clients, while `redisgo`'s explicit `Pipeline10` runs 10 commands in **14.5 µs** (0 allocs).

See [benchmarks/README.md](benchmarks/README.md) for full in-memory and loopback TCP tables, `reads/op` & `writes/op` metrics, methodology, and run commands.
