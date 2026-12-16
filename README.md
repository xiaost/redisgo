# redisgo

[![Go Reference](https://pkg.go.dev/badge/github.com/xiaost/redisgo.svg)](https://pkg.go.dev/github.com/xiaost/redisgo)

`redisgo` is a lean, high-performance RESP2 Redis client for Go: one server, protocol-focused, and zero external dependencies.
A call that breaks protocol rules fails before I/O, with an error that says what to write instead.
`Exec`, `OK`, `Int`, `Int64`, `Float64`, and `Bool` do not allocate, and `String` allocates only the string it returns: see [Performance](#performance).
Subpackage `redistest` lets tests verify exact wire commands and simulate any Redis reply in memory, with no server and zero production overhead.

```sh
go get github.com/xiaost/redisgo
```

It needs Go 1.25 or later.

## The model

```go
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
```

A `Client` is a pool of connections to one server, safe for concurrent use.
Every method that runs a command takes one `Command`, made by one of:

- `Cmd`, from a command name and arguments, for any Redis or module command (call `Command.Blocking` for a blocking command);
- `Script.Cmd` and `Script.CmdSHA`, for a Lua script.

| Job | API |
| :--- | :--- |
| Run a command, discarding the reply | `Exec` |
| Read one value | `OK`, `String`, `Bytes`, `Int`, `Int64`, `Float64`, `Bool`, `Strings`, `BytesSlice`, `StringMap` |
| Read several values, or one that may be nil | `Scan`, with `Optional` |
| Read into a reused buffer, or in place without a copy | `AppendBytes`; `WithReply` with `Reply.RawBytes` and `Reply.Array` |
| Send several commands in one round trip | `Pipeline` |
| Run a transaction | `Tx` |
| Run it only if watched keys did not change | `Watch`, with `Conn.Tx` inside |
| Iterate over keys, a set, a hash, a sorted set | `ScanKeys`, `SScan`, `HScan`, `ZScan`; `ScanPage` to resume from a cursor |
| Run a Lua script | `NewScript` and `Script.Cmd`; `LoadScript` and `Script.CmdSHA` to send only the digest |
| Receive Pub/Sub messages | `Subscribe` or `PSubscribe`, then `Subscription.Receive` |
| Read what the server runs | `Monitor` |
| Run several commands on one connection | `WithConn`; `Client.Dial` for a `Conn` to keep |
| Test wire commands and stub replies in memory | `redistest.NewServer` |

The names without a type are methods of `Client`; `NewScript` is a function, and `Optional` is a generic type.
A `Conn` has the same methods with the same signatures, except `WithConn`, `Subscribe`, `PSubscribe`, and `Monitor`.
The [godoc](https://pkg.go.dev/github.com/xiaost/redisgo) has an example of each job.

## Testing with redistest

Subpackage `github.com/xiaost/redisgo/redistest` runs an in-memory RESP2 server over buffered in-memory connections (no sockets, zero production overhead):

```go
srv := redistest.NewServer(func(cmd []string) redistest.Reply {
	switch cmd[0] {
	case "SET":
		return redistest.OK
	case "GET":
		return redistest.Bulk("hello")
	default:
		return redistest.Reply{}
	}
})
defer srv.Close()

client := srv.Client()
defer client.Close()

ctx := context.Background()
_ = client.Exec(ctx, redisgo.Cmd("SET", "k", "hello", "EX", redisgo.Seconds(time.Minute)))
v, _ := client.String(ctx, redisgo.Cmd("GET", "k"))
fmt.Println(v)
fmt.Println(srv.Commands())
```

```text
hello
[[SET k hello EX 60] [GET k]]
```

## Coming from go-redis

`rdb` is a go-redis client, `client` one of this package.

| go-redis | redisgo |
| :--- | :--- |
| `redis.NewClient(&redis.Options{Addr: "localhost:6379", DB: 1})` | `redisgo.Open("localhost:6379", redisgo.WithDB(1))` |
| `rdb.Get(ctx, "key").Result()` | `client.String(ctx, redisgo.Cmd("GET", "key"))` |
| `errors.Is(err, redis.Nil)` | `errors.Is(err, redisgo.ErrNil)` |
| `rdb.Get(ctx, "n").Int64()` | `client.Int64(ctx, redisgo.Cmd("GET", "n"))` |
| `rdb.Set(ctx, "key", "value", time.Minute).Err()` | `client.Exec(ctx, redisgo.Cmd("SET", "key", "value", "EX", redisgo.Seconds(time.Minute)))` |
| `rdb.SetNX(ctx, "lock", "owner", 30*time.Second).Result()` | `client.OK(ctx, redisgo.Cmd("SET", "lock", "owner", "NX", "EX", redisgo.Seconds(30*time.Second)))` |
| `rdb.Del(ctx, "a", "b").Result()` | `client.Int64(ctx, redisgo.Cmd("DEL", "a", "b"))` |
| `rdb.Incr(ctx, "n").Result()` | `client.Int64(ctx, redisgo.Cmd("INCR", "n"))` |
| `rdb.Expire(ctx, "key", time.Minute).Result()` | `client.Bool(ctx, redisgo.Cmd("EXPIRE", "key", redisgo.Seconds(time.Minute)))` |
| `rdb.TTL(ctx, "key").Result()` | `client.Int64(ctx, redisgo.Cmd("TTL", "key"))`, in seconds, as Redis replies |
| `rdb.HSet(ctx, "user", "name", "ann", "age", 30).Result()` | `client.Int64(ctx, redisgo.Cmd("HSET", "user", "name", "ann", "age", 30))` |
| `rdb.HGetAll(ctx, "user").Result()` | `client.StringMap(ctx, redisgo.Cmd("HGETALL", "user"))` |
| `rdb.MGet(ctx, "a", "b").Result()` | `client.Scan(ctx, redisgo.Cmd("MGET", "a", "b"), &values)`, into a `[]redisgo.Optional[string]` |
| `rdb.LPush(ctx, "queue", "a", "b").Result()` | `client.Int64(ctx, redisgo.Cmd("LPUSH", "queue", "a", "b"))` |
| `rdb.BLPop(ctx, 0, "queue").Result()` | `client.Strings(bctx, redisgo.Cmd("BLPOP", "queue", 0).Blocking())` |
| `rdb.ZAdd(ctx, "rank", redis.Z{Score: 1, Member: "ann"}).Result()` | `client.Int64(ctx, redisgo.Cmd("ZADD", "rank", 1, "ann"))` |
| `rdb.ZRangeWithScores(ctx, "rank", 0, -1).Result()` | `client.Scan(ctx, redisgo.Cmd("ZRANGE", "rank", 0, -1, "WITHSCORES"), &members)`, into a `[]redisgo.ZMember` |
| `rdb.Publish(ctx, "events", "hi").Result()` | `client.Int64(ctx, redisgo.Cmd("PUBLISH", "events", "hi"))` |
| `rdb.Subscribe(ctx, "events")` and `pubsub.ReceiveMessage(ctx)` | `client.Subscribe(ctx, "events")` and `sub.Receive(ctx)` |
| `rdb.Pipelined(ctx, fn)` | `client.Pipeline(ctx, func(p redisgo.Pipeline) error {`, with `p.Send(redisgo.Cmd("INCR", "n"))` and `p.RecvInt64()` |
| `rdb.TxPipelined(ctx, fn)` | `client.Tx(ctx, func(tx redisgo.Tx) error {`, with `tx.Send(redisgo.Cmd("INCR", "n"))`, `tx.Send(redisgo.Cmd("EXPIRE", "n", redisgo.Seconds(time.Hour)))`, and `tx.ExecScan(&n, nil)` |
| `rdb.Watch(ctx, fn, "balance")` | `client.Watch(ctx, []string{"balance"}, func(conn *redisgo.Conn) error {`, with `conn.Tx(ctx, func(tx redisgo.Tx) error {` |
| `errors.Is(err, redis.TxFailedErr)` | `errors.Is(err, redisgo.ErrTxAborted)` |
| `rdb.Eval(ctx, src, []string{"key"}, "arg").Result()` | `client.String(ctx, redisgo.Cmd("EVAL", src, 1, "key", "arg"))` |
| `redis.NewScript(src).Run(ctx, rdb, []string{"key"}, "arg").Result()` | `client.String(ctx, redisgo.NewScript(src).Cmd([]string{"key"}, "arg"))` |
| `rdb.Scan(ctx, 0, "user:*", 100).Iterator()` | `client.ScanKeys(ctx, redisgo.WithMatch("user:*"), redisgo.WithCount(100))` |
| `rdb.Do(ctx, "BF.ADD", "visitors", "ann").Bool()` | `client.Bool(ctx, redisgo.Cmd("BF.ADD", "visitors", "ann"))` |

What behaves otherwise:

- A command is sent once.
  go-redis retries a command after a network error, up to 3 times by default; this client never does, because a command that failed may have run.
- A raw `time.Duration` is refused by `Cmd`, where the Do of go-redis sends it as nanoseconds: use `Seconds`, `Milliseconds`, or a float via `ttl.Seconds()`.
  Non-whole multiples such as `redisgo.Seconds(1500*time.Millisecond)` are refused rather than rounded or switched to `PX`.
- Blocking commands opt in via `Command.Blocking` with a cancelable or deadline `ctx`.
- `SELECT`, `AUTH`, and other state-mutating commands are refused by single-command `Client` methods: see Connection state below.
- A map is refused as an argument because Go maps have no order: put alternating keys and values in a `[]any`.
- Pipeline replies are read in order inside the callback by the Recv methods of `Pipeline`, or by `Tx.ExecScan`, not from per-call result handles.
- `Watch` passes the callback a `Conn`, and its transaction is `Conn.Tx`.
- `Subscribe` returns once Redis confirmed the subscription.
  A `Subscription` whose connection fails ends; nothing resubscribes automatically.
- `Script.Cmd` sends `EVAL`, and `Script.CmdSHA` sends `EVALSHA`.
  Neither falls back to the other on `NOSCRIPT`, as go-redis does: a script that wrote and then failed would run twice.
- Not supported: Cluster (`MOVED`, `ASK`), Sentinel, RESP3, client-side caching, and sharded Pub/Sub.
  Refused with an error that says so: `HELLO` with a protocol other than `2`, `SSUBSCRIBE`, `SUNSUBSCRIBE`, `SYNC`, `PSYNC`, `REPLCONF`, and `CLIENT REPLY` with `OFF` or `SKIP`.
  There are no hooks for logging or metrics, and no struct mapping.

## Rules the compiler does not check

- **Nil.**
  A nil reply is `ErrNil` from every getter except `OK`, and from `Exec` unless the command ran a script or function (`EVAL`, `EVAL_RO`, `EVALSHA`, `EVALSHA_RO`, `FCALL`, `FCALL_RO`).
  `OK` reports nil as false, `Scan` into a single `Optional` leaves `Valid` false, and `WithReply` passes it to the callback, where `Reply.IsNil` reports it.
  In a positional `Scan`, a nil element fits an `Optional` (not valid) and a slice or map destination (`[]byte` included, as nil).
  For whole-array destinations, only `[][]byte` and `[]Optional` accept nil elements, like `BytesSlice`.
  Anywhere else a nil element fails with `ErrTypeMismatch`, including in `Strings` and `StringMap`.
  Discarded batch replies (`Tx.Exec`, `Pipeline.Skip`, `Pipeline.Drain`, and unread callback replies) ignore nil.
- **Numbers.**
  `Exec` discards an integer reply, including `0` (`EXPIRE` of a missing key is not an error).
  Use `Bool` or `Int64` to read the result.
  Getters parse numbers strictly as Redis writes them: `Int64` rejects plus signs and leading zeros; `Float64` rejects underscores, hex floats, and integers that `int64` holds but `float64` would round; `Bool` accepts only `1` or `0`.
  Anything else returns `ErrTypeMismatch`, naming the getter that fits when one does.
- **Error replies.**
  An error reply nested in an array reply, such as from a script, is returned as a `RedisError` by `Exec`, array getters, and `Scan`.
  `WithReply`, `Pipeline.RecvReply`, and `Tx.ExecReply` pass the array to the callback, which inspects nested errors via `Reply.Err` (through `Reply.Array`) or `Reply.Scan`, and return the callback's error as-is.
- **Durations.**
  Raw `time.Duration` is refused by `Cmd`.
  Use `Seconds` for whole seconds (`redisgo.Seconds(ttl)`), `Milliseconds` for whole milliseconds (`redisgo.Milliseconds(ttl)`), or `ttl.Seconds()` for fractional seconds (such as `BLPOP 0.5`).
  `Seconds` and `Milliseconds` encode exact signed integers (including `0` and negatives) and refuse non-whole multiples such as untyped Seconds of 60 (60ns) or `redisgo.Seconds(1500*time.Millisecond)`.
- **Arguments of `Cmd`.**
  Accepted types: `string`, `[]byte`, `bool` (`"1"`/`"0"`), signed/unsigned integers, `float32`, `float64`, `Seconds`, `Milliseconds`, and flattened slices (`[]string`, `[][]byte`, `[]bool`, `[]int`, `[]int32`, `[]int64`, `[]uint32`, `[]uint64`, `[]float32`, `[]float64`, `[]any` up to depth 8).
  Command names cannot be empty or contain whitespace or control bytes (`<= 0x20` or `0x7F`).
  Maps, `time.Time`, `net.IP`, pointers, and other slices or named types are refused with what to pass instead.
- **Scan.**
  With one slice or map destination (other than `*[]byte`), `Scan` reads the whole array reply.
  Otherwise `Scan` is positional: one destination per element, untyped `nil` to skip one.
  `Tx.ExecScan` takes one destination per queued command and refuses a mismatched count before sending `EXEC`.
  Maps (`Scan` or `StringMap`) reject duplicate fields: use `[]FieldValue` to keep every pair.
- **Commands with dedicated APIs.**
  `MULTI`, `EXEC`, `DISCARD`, `WATCH`, `UNWATCH`, `SUBSCRIBE`, `PSUBSCRIBE`, `UNSUBSCRIBE`, `PUNSUBSCRIBE`, and `MONITOR` are always refused, naming the dedicated API (`Tx`, `Watch`, `Subscribe`, `Subscription`, `Monitor`).
- **Callbacks.**
  `Pipeline` drains unread replies when its callback returns nil and returns the first error among them.
  When the callback returns an error, unsent commands are dropped; already-flushed commands may have run.
  After a refused `Pipeline.Send`, later sends are skipped; earlier ones run if the callback returns nil, and the call returns the refusal.
  `Tx` sends `MULTI` lazily and commits on `Tx.Exec`, `Tx.ExecScan`, `Tx.ExecReply`, or nil callback return; a refused `Send`, `Tx.Discard`, or callback error before commit executes nothing.
  Re-entrant I/O on a `Conn` or `Subscription` inside its callback, or a receive inside `Pipeline.RecvReply`, returns `ErrPending`.
  `Reply.RawBytes`, `Reply.Array`, and the `Conn` of `WithConn` are valid only inside their callbacks.
- **Connection state.**
  Single-command `Client` methods refuse state-mutating and connection-dependent commands (`SELECT`, `AUTH`, `HELLO` with `AUTH` or `SETNAME`, `RESET`, `QUIT`, `ASKING`, `READONLY`, `READWRITE`, `CLIENT` with `SETNAME`/`SETINFO`/`CACHING`/`NO-EVICT`/`NO-TOUCH`/`TRACKING`/`KILL`, `SCRIPT DEBUG`, `WAIT`, `WAITAOF`).
  Use an option (`WithDB`, `WithPassword`, `WithClientName`), or `WithConn` / `Pipeline`.
  A pooled `Conn` that ran a state-mutating command is closed on release instead of returned to the pool; `WAIT` and `WAITAOF` leave it reusable.
- **Blocking and cancellation.**
  Ordinary calls check `ctx.Err` before I/O and bound reads and writes by the earlier of the deadline of `ctx` and the configured timeout (30s defaults).
  Call `Command.Blocking` on blocking commands (`BLPOP`, `BRPOP`, `XREAD BLOCK`, or `WAIT` on a `Conn`): it skips `WithReadTimeout` until the first reply byte (re-arming `WithReadTimeout` for the rest of the frame), watches `ctx.Done` and `Client.Close`, closes an interrupted `Conn`, requires a `ctx` that can end, and is refused in `Pipeline` and `Tx`.
  A `WithReadTimeout` timeout on a non-blocking read wraps `os.ErrDeadlineExceeded` and notes conditionally that blocking commands need `Command.Blocking`.
  The default TCP dialer enables TCP Keepalive (`15s` idle, `5s` interval, `3` probes) as a dead-peer backstop on idle connections.
- **Lifecycle.**
  Close what you open: a `Client`; a `Conn` from `Dial`, `DialURL`, `NewConn`, or `Client.Dial`; a `Subscription`.
  Nil or zero `Client`, `Conn`, or `Subscription`, and zero or post-callback `Pipeline` or `Tx`, return `ErrClosed` (no-op in `Close`).
  Nil `ctx`, `net.Conn`, option, callback, or pointer destination is refused.

## Errors

| Error | Meaning |
| :--- | :--- |
| `ErrInvalidArgument` | Invalid caller input. Returned before I/O regardless of connection or `ctx` state on single-command `Client` calls, and when the callback runs in scoped calls. |
| `ErrNil` | Nil reply where the return type cannot represent nil. |
| `ErrTypeMismatch` | Reply does not fit the getter or `Scan` destinations (wrong type, format, precision, count, disallowed nil, or duplicate map field). The command ran. |
| `ErrTxAborted` | `EXEC` replied nil because a watched key changed. Retry `Watch`. |
| `ErrClosed` | The `Client`, `Conn`, or `Subscription` is closed (by `Close` or an earlier fatal error). |
| `ErrPending` | Re-entrant I/O on a `Conn` or `Subscription` inside its callback, or a receive inside `Pipeline.RecvReply`. |
| `ErrNoPending` | A `Pipeline` receive with no reply left, or `Pipeline.Skip` past remaining replies. |
| `ErrProtocol` | Invalid or oversized RESP2 (>512MB bulk/line, >512M array elements, >64 nesting depth), or an unexpected reply/push on internal commands or `Subscription`. Closes the connection. |
| `RedisError` | A Redis server error reply. `RedisError.Code` returns its leading code word. |

Match sentinels with `errors.Is`.
Network and `ctx` errors are returned as-is.
A timeout caused by `ctx.Deadline` matches `context.DeadlineExceeded`; one caused by `WithReadTimeout`, `WithWriteTimeout`, or `WithDialTimeout` matches `os.ErrDeadlineExceeded`.

A refusal names what is wrong and ends with what to write instead:

```text
redisgo: invalid argument: args[1] (time.Duration): no unit: pass Seconds(v) or Milliseconds(v) or v.Seconds()
```

Refusals and mismatches never quote keys, values, replies, or credentials.
Inspect Redis errors with `errors.As`:

```go
var re redisgo.RedisError
if errors.As(err, &re) && re.Code() == "WRONGTYPE" {
	fmt.Println("the key holds another type")
}
```

## Options

`Open` and `OpenURL` take `Option`; `Dial` and `DialURL` take `DialOption`; `NewConn` and `Client.Dial` take `ConnOption`.
An option outside its scope does not compile.

| Option | Default | Scope |
| :--- | :--- | :--- |
| `WithReadTimeout` | 30s per reply; 0 disables | `ConnOption` |
| `WithWriteTimeout` | 30s per write; 0 disables | `ConnOption` |
| `WithReadBuffer` | 2048 bytes (100..512MB) | `ConnOption` |
| `WithWriteBuffer` | 2048 bytes (1..512MB) | `ConnOption` |
| `WithDialTimeout` | 5s for dial + TLS + handshake; 0 disables | `DialOption` |
| `WithDB` | 0 (no `SELECT` sent) | `DialOption` |
| `WithUsername` | default Redis user | `DialOption` |
| `WithPassword` | none (no `AUTH` without it or `WithUsername`) | `DialOption` |
| `WithClientName` | none (no `CLIENT SETNAME` sent) | `DialOption` |
| `WithTLSConfig` | off except `rediss://`; nil refused | `DialOption` |
| `WithNetwork` | `tcp` (also `tcp4`, `tcp6`, `unix`) | `DialOption` |
| `WithNetDialer` | `net.Dialer` with TCP Keepalive; nil refused | `DialOption` |
| `WithDialer` | dials the `Open` address; nil, address, `DialOption`, and `OpenURL` refused with it | `Option` |
| `WithMaxIdle` | 16 (0..65536); 0 keeps none idle | `Option` |
| `WithMaxActive` | 0 (no limit) | `Option` |
| `WithMaxIdleTime` | 5m; 0 disables | `Option` |
| `WithMaxConnTime` | 0 (disabled) | `Option` |
| `WithHealthCheck` | 0 (disabled) | `Option` |
| `WithMatch` | none (all elements) | `ScanOption` |
| `WithCount` | none (Redis default 10) | `ScanOption` |
| `WithType` | none (all key types) | `ScanKeysOption` |

Zero disables optional features and is refused where off is impossible (buffers, network).
Negative values and nil options are refused.
Options apply left-to-right and override URL settings.
`OpenURL` and `DialURL` accept `redis://`, `rediss://`, and `unix://` URLs (see `DialURL` godoc).
`ScanKeys` takes `ScanKeysOption`; `SScan`, `HScan`, and `ZScan` take `ScanOption` so `WithType` compiles only with `ScanKeys`.

## Performance

The allocation contract, enforced by tests on `Client` and `Conn`, for an inline non-blocking `Cmd` under a cancelable `ctx` with a deadline, reply up to 64KB, up to 1024 top-level or 4096 nested array elements:

| allocs/op | Calls |
| :--- | :--- |
| 0 | `Exec`, `OK`, `Int`, `Int64`, `Float64`, `Bool`, `AppendBytes`, `WithReply` with `Reply.RawBytes` |
| 0 | `Scan` and `Pipeline.RecvScan` into numeric and bool destinations (plain or `Optional`) and reused `*[]byte` |
| 0 | pooled `Pipeline`, `Tx`, and `WithConn`; `Subscription.ReceiveReply` |
| 1 | `String` and `Bytes` (returned value only); `Subscription.Receive` on a named channel (payload only) |

`Strings`, `BytesSlice`, and `StringMap` allocate only what they return.
A `Command` kept in a variable or passed through an interface escapes its arguments to the heap.
`Command.Blocking` allocates its cancellation watch, and `Subscription` allocates when switching to a different `ctx`.

`go test -run '^$' -bench . -benchmem -benchtime=1s .` measures these calls.
[benchmarks/README.md](benchmarks/README.md) compares `redisgo` with redigo, go-redis, and rueidis.
