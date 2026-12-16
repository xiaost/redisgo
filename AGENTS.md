# AGENTS.md

`redisgo` is a lean, high-performance RESP2 Redis client for Go, written for AI-agent callers: one server, protocol-focused, and zero external dependencies in the root module (including `redistest`).
Comparative benchmarks live in the standalone `benchmarks/` sub-module.

## Charter

Every decision in this repository is measured against this section.

### Caller & Promise

Every caller and maintainer is an AI agent: typing costs it nothing, it does not notice silent bugs, and invariants live in tests rather than memory.

The library makes three co-equal promises:
- **Correct**: a call that compiles does what it reads as at the RESP2 protocol level, or fails and says what to write instead.
- **Fast**: the call an agent writes first is the fast one, and hot paths do not allocate.
- **Testable**: callers verify exact emitted wire commands and simulate any Redis reply in memory, with no server and zero production overhead.

A hot path is per-command or per-message work: building a `Command`, encoding, buffering, reply parsing, pooling, getters, `Scan`, `Pipeline`, `Tx`, and `Subscription.Receive`.

### Scope

- Protocol-level RESP2 client for one Redis server; no command catalog, no per-command syntax checker, no logging/metrics hooks, no caching, no struct mapping, no auto-resubscribe, no Cluster (`MOVED`/`ASK`), no Sentinel, no RESP3.
- The library constructs Redis command syntax only for this closed set: handshakes (`AUTH`, `SELECT`, `CLIENT SETNAME`), health checks (`PING`), transactions (`MULTI`, `EXEC`, `DISCARD`, `WATCH`, `UNWATCH`), Pub/Sub (`SUBSCRIBE`, `PSUBSCRIBE`, `UNSUBSCRIBE`, `PUNSUBSCRIBE`), `MONITOR`, scripts (`SCRIPT LOAD`, `EVAL`, `EVALSHA`), and the `SCAN` iterators (`SCAN`, `SSCAN`, `HSCAN`, `ZSCAN`).
- Beyond those, it inspects only four closed case-insensitive command lists (matched by encoded wire text after argument flattening, regardless of Go argument type such as `string`, `[]byte`, or integer):
  1. **Not supported** (always refused): `HELLO` with protocol != `2`, `SSUBSCRIBE`, `SUNSUBSCRIBE`, `SYNC`, `PSYNC`, `REPLCONF`, and `CLIENT REPLY` with `OFF` or `SKIP`.
  2. **Dedicated APIs** (always refused): `MULTI`, `EXEC`, `DISCARD`, `WATCH`, `UNWATCH`, `SUBSCRIBE`, `PSUBSCRIBE`, `UNSUBSCRIBE`, `PUNSUBSCRIBE`, and `MONITOR`.
  3. **Connection state** (exhaustive):
     - *State-mutating / self-closing* (refused on single-command `Client` calls; closes a pooled `Conn` on release when run inside `WithConn`, `Pipeline`, `Tx`, or `Watch`): `SELECT`, `AUTH`, `HELLO` with `AUTH` or `SETNAME`, `RESET`, `QUIT`, `ASKING`, `READONLY`, `READWRITE`, `CLIENT` with `SETNAME`, `SETINFO`, `CACHING`, `NO-EVICT`, `NO-TOUCH`, `TRACKING`, or `KILL`, and `SCRIPT DEBUG`. (`QUIT` and `RESET` are also refused inside `Tx`; `RESET` is refused inside `Watch`.)
     - *Connection-dependent* (refused on single-command `Client` calls only; pooled `Conn` stays reusable in `WithConn` / `Pipeline`): `WAIT`, `WAITAOF`.
  4. **Script/function nil**: `EVAL`, `EVAL_RO`, `EVALSHA`, `EVALSHA_RO`, `FCALL`, `FCALL_RO` (whose nil reply is no error for `Exec`).
- Every other command, including module and Redis-compatible server commands, is sent on the wire as written.
- Add a feature only for a job the present API cannot do, never because another client has it.

### Principles

In order of weight (earlier wins on conflict):

1. **Never silently wrong.**
   - Never guess, round, truncate, convert implicitly, drop, or retry a command (not even after a write fails on a dead pooled connection; `WithMaxIdleTime` and `WithHealthCheck` replace stale connections beforehand).
   - No false friends with Redis, the Go stdlib, or go-redis: mismatches must fail to compile or fail on the first call without a server.
   - No lost errors: discarded replies return the first error reply in order (including errors nested in arrays and replies left unread by a callback returning nil).
     Replies passed to `func(*Reply) error` belong to the callback (read nested errors via `Reply.Err`); callback errors are returned as-is.
2. **Fail at the earliest point within protocol scope.**
   - Enforce framing, closed argument types, formatting wrappers (`Seconds`, `Milliseconds`), command-name whitespace/control bytes (`<= 0x20` or `0x7F`), RESP2 bounds, control-command lists, `Command.Blocking()` checks, options/URLs, and `Scan` destinations before borrowing a connection or doing I/O (or when a callback runs).
   - Business command syntax, option names, argument order, and command-specific unit or zero semantics are left to Redis and upper-layer `redistest` tests.
3. **Safe without care.**
   - The library owns connection lifecycles: callbacks and iterators borrow and return connections; callers close only `Client`, `Conn`, and `Subscription`.
   - Returned values are owned by the caller; connection memory is exposed only inside `func(*Reply) error` via `RawBytes` and `Array`.
   - Nil or zero `Client`, `Conn`, or `Subscription` returns `ErrClosed` (no-op in `Close`), as do zero or post-callback `Pipeline` and `Tx`.
     Nil `ctx`, option, callback, or pointer destination is refused; untyped `nil` skips an element in `Scan`.
   - Callback panics pass through after closing any lent or dirty connection (`recover` is never called).
   - Blocking waits are bounded by `ctx` (`Command.Blocking()` refuses a `ctx` that cannot end); the default TCP dialer adds Keepalive as a dead-peer backstop on idle connections.
4. **Fast and testable.**
   - **Performance**: preserve the allocation contract below; never add escaping `any`/reflection, hot-path mock hooks, or unbounded buffer growth.
     Hot-path changes must report before/after numbers in the commit body; regressions without a principle 1–3 reason are forbidden, and `benchmarks/README.md` must add no new scenario where another client leads.
     Never batch across goroutines (`Pipeline` is explicit batching).
   - **Testability**: `redistest` plugs in at the `net.Conn` boundary via `WithNetDialer`, costing production zero nanoseconds and zero allocations while exercising the full RESP2 wire path without sockets or a live Redis.
5. **One way, few rules.**
   - One API per job (`Command` everywhere, `Pipeline`, `Tx`/`Watch`, `redistest.NewServer`); no convenience aliases or optional-by-position parameters.
   - Remove undocumented caller rules before documenting them; a second API for a job exists only for a measured speed gain opted into by name (`AppendBytes`, `WithReply`).

### Errors & Godoc

- **Refusals (`ErrInvalidArgument`)**: returned before I/O, naming the bad argument/type and ending with an instruction: `pass <expr>` (`v` is the refused value), `use <name>` (exported module symbol), `leave it out`, `not supported`, or a short imperative (` or ` joins alternatives).
  Same mistake gives the same text; a test verifies hint form, type-checks `<expr>`, and resolves `<name>`.
- **Mismatches (`ErrTypeMismatch`)**: command ran, but reply type, numeric/bool format, exact precision, element count, disallowed nil, or duplicate map field does not fit; names what was asked, what arrived, and what getter fits when one does.
- **Redaction**: never quote keys, values, replies, command names with user text, or URL credentials in errors made here (numbers/durations that are themselves the mistake may be shown).
- **Pass-through & timeouts**: return `RedisError` (cutting echoed `AUTH` handshake args only), network errors, and `ctx` errors as-is.
  `ctx` deadline timeouts match `context.DeadlineExceeded` (once `ctx.Err()` reports it); option timeouts match `os.ErrDeadlineExceeded`.
  A `WithReadTimeout` error on a non-blocking read is a wrapped `os.ErrDeadlineExceeded` (not `ErrInvalidArgument`) whose message notes conditionally that blocking commands need `Command.Blocking`.
- **Sentinels (8)**: `ErrNil`, `ErrClosed`, `ErrInvalidArgument`, `ErrTypeMismatch`, `ErrProtocol` (invalid/oversized RESP2 or unexpected reply/push on internal commands or `Subscription`; closes conn), `ErrTxAborted`, `ErrPending` (re-entrant I/O on `Conn`/`Subscription` inside a callback, or `Pipeline` receive inside `RecvReply`), `ErrNoPending`.
- **Godoc**: state units, defaults, zero/nil behavior, ownership, errors (cross-referencing via `Errors as Exec.`), and when to choose between paired APIs, backed by `Example` functions.

### Ties & Deciding

Ties follow: Redis docs (names/syntax) -> Go stdlib (`context` first, `errors.Is`, `iter.Seq2`, `database/sql` for `Scan`, `httptest` for `redistest`) -> go-redis (behavior) -> existing names (`WithMaxX`, `ErrX`, `RecvX`).

Before adding or changing exported API, verify: (1) can an AI agent call it right from memory or fail at the earliest protocol point? (2) does an existing API already cover it? (3) can any caller rule be removed into types? (4) can any value/reply/timing fail silently? (5) does every refusal say what to write?

### Decided Cases

Follow the nearest case; stop and ask the owner if none decides.
Add new decisions in a `docs(agents)` commit before changing code.

- **Formatting types & arguments of `Cmd`.**
  Closed argument set: `string`, `[]byte`, `bool` (`"1"`/`"0"`), signed/unsigned ints, `float32`, `float64`, `Seconds`, `Milliseconds`, and flattened slices (`[]string`, `[][]byte`, `[]bool`, `[]int`, `[]int32`, `[]int64`, `[]uint32`, `[]uint64`, `[]float32`, `[]float64`, `[]any` up to depth 8).
  `type Seconds time.Duration` and `type Milliseconds time.Duration` encode exact signed integers (including `0` and negatives) and refuse non-whole multiples (catching `Seconds(60)` = 60ns and `Seconds(1500*time.Millisecond)`).
  Refused with hints: raw `time.Duration` (`pass Seconds(v) or Milliseconds(v) or v.Seconds()`), raw `time.Time` (`pass v.Unix() or v.UnixMilli() or v.Format(time.RFC3339Nano)`), raw `net.IP` (`pass v.String() or []byte(v)`), maps (unordered), and any other slice or named type.
  No `Forever` constant. (1, 2, 5)
- **`Command`.**
  Every command-running method takes a `Command` from `Cmd(name, args...)` (inlineable, 0 allocs), `Script.Cmd`, or `Script.CmdSHA`.
  `Cmd` refuses empty names or names containing bytes `<= 0x20` or `0x7F` (false-friend `redis-cli` guard, fixed redacted hint without echoing the name).
  `Command.Blocking()` (value receiver) returns a blocking copy; `Command` carries no reply type. (1, 2, 4, 5)
- **Blocking, cancellation & Keepalive.**
  Ordinary calls check `ctx.Err()` before I/O and bound reads/writes by `min(ctx.Deadline(), timeout)` (30s defaults, 0 allocs, no `AfterFunc`); unlike `net/http`, canceling `ctx` does not interrupt an in-flight non-blocking read/write (if `ReadTimeout` fires after cancellation, `os.ErrDeadlineExceeded` is returned unless `ctx`'s deadline expired; `WithReadTimeout(0)` with a cancel-only `ctx` waits until reply).
  `Command.Blocking()` skips `ReadTimeout` until the first reply byte arrives (re-arming `ReadTimeout` for the rest of the frame), watches `ctx.Done()` and `Client.Close` (including on connections lent to `WithConn`, not standalone `Dial`/`Client.Dial` connections), closes any interrupted `Conn` (pooled or standalone), refuses a `ctx` with `ctx.Done() == nil` and no deadline, is allowed in `WithConn` and `Watch` (outside `Tx`), and is refused in `Pipeline.Send` and `Tx.Send`.
  `Subscription.Receive`, `Subscription.ReceiveReply`, and `Monitor` skip `ReadTimeout` until the first byte, watch `ctx.Done()` and `Client.Close`, and allow an unending `ctx` (callers end them via `Close` or `break`).
  `Client.Close` returns immediately after closing idle connections and interrupting waits; non-blocking in-flight commands finish and close their connections on release.
  The default TCP dialer sets `net.KeepAliveConfig{Enable: true, Idle: 15*time.Second, Interval: 5*time.Second, Count: 3}` to detect dead peers on idle TCP connections where OS-supported (not unix sockets, `WithNetDialer`, or peers whose kernel still ACKs). (1, 3, 4)
- **Testability (`redistest`).**
  Subpackage `github.com/xiaost/redisgo/redistest` (stdlib + `redisgo` only) provides `NewServer(handler func(cmd []string) Reply) *Server`, `(*Server).Close() error`, `(*Server).Dialer()`, `(*Server).Client(opts ...redisgo.Option) *redisgo.Client` (calls `redisgo.Open` with `WithNetDialer(s.Dialer())` appended last and panics on `WithTLSConfig` or if `Open` returns an error; the in-memory server speaks plain RESP2, not TLS), `(*Server).Commands() [][]string` (all received commands in arrival order), `(*Server).Reset()` (clears command log only), `(*Server).Message(channel, payload string)`, `(*Server).PMessage(pattern, channel, payload string)`, `(*Server).MonitorLine(line string)`, and opaque `Reply` values (`OK`, `Nil`, `NilArray`, `CloseConn`, `Status`, `Bulk`, `BulkBytes`, `Int`, `Array`, `Err`).
  Runs over buffered in-memory `net.Conn`s with full deadline support (not `net.Pipe`).
  `handler` may be called concurrently across connections and may block (to test `Blocking()` and `ReadTimeout`).
  If `handler == nil`, control commands (`AUTH`, `SELECT`, `CLIENT SETNAME`, `PING`, `MULTI`/`EXEC`/`DISCARD`/`WATCH`/`UNWATCH`, `SUBSCRIBE`/`PSUBSCRIBE`/`UNSUBSCRIBE`/`PUNSUBSCRIBE`, `MONITOR`) use default protocol handling and other commands reply `OK`.
  If `handler != nil`, returning zero `Reply{}` delegates control commands to default handling and replies `-ERR redistest: unhandled command` for unstubbed business commands; a non-zero `Reply` overrides even control commands (e.g. `NilArray` on `"EXEC"` for `ErrTxAborted`).
  Inside `MULTI`, queued commands reply `+QUEUED` without calling `handler`, and `EXEC` runs `handler` for each queued command (unless `handler` overrides `"EXEC"` itself). (1, 4, 5, ties)
- **Getters, `Scan`, Nil & Integers.**
  Getters on `Client` and `Conn`: `OK`, `String`, `Bytes`, `Int`, `Int64`, `Float64`, `Bool`, `Strings`, `BytesSlice`, `StringMap`, alongside `Exec`, `AppendBytes`, `WithReply`, and `Scan`.
  Top-level nil reply is `ErrNil` from every getter except `OK` (`false`), from `Scan` unless the sole destination is `*Optional[T]`, and from `Exec` unless the command is in the script/function nil list.
  Discarded batch replies (`Tx.Exec`, `Pipeline.Skip`, `Pipeline.Drain`, unread replies) ignore nil.
  In `Scan`, a single non-`[]byte` slice or map destination reads the whole array (only `*[][]byte` and `*[]Optional[T]` accept nil elements, like `BytesSlice`); otherwise `Scan` is positional (1 dest per element, `nil` skips, non-array is 1 element, and nil array elements fit `*Optional[T]` or slices/maps including `*[]byte`; top-level nil always returns `ErrNil` except for a sole `*Optional[T]`; errors precede mismatches).
  `Tx.ExecScan` maps one destination per queued command (refusing mismatched count before `EXEC`) using the same element rules as positional array `Scan` (`*Optional[T]` for nullable queued replies).
  `Exec` discards integer replies including `0`. (1, 5, ties)
- **Handles, `Watch`, `MULTI`, Batches, Options, Scripts & Streams.**
  `Pipeline` and `Tx` are value handles valid only during their callback; `*Conn` (from `WithConn`) and `*Reply` are not retained past callbacks.
  `Watch` guards at most one `Tx` (a second `Tx` inside the same `Watch` is refused).
  `Tx` sends `MULTI` lazily on first buffer flush or commit (explicit `Exec`/`ExecScan`/`ExecReply`, or implicitly when the callback returns nil), waiting for `MULTI`'s `+OK` before sending queued commands and `EXEC` (1 over 4); any refusal before commit (`Tx.Send`, `ExecScan`, `ExecReply`), `Discard`, or callback error before commit executes nothing (discarding locally if `MULTI` was not yet flushed, or sending `DISCARD` if it was).
  `Pipeline.Send` flushes when full; a refused `Send` stops later sends, runs earlier ones if callback returns nil, and returns the refusal; callback errors stop unsent writes.
  Option zero turns features off (refused where off is impossible: buffers, network); negative values and `nil` (`WithTLSConfig(nil)` included) are refused; options compose left-to-right over URL settings.
  `Script` caches its SHA1 for `Script.Cmd`, `Script.CmdSHA`, and `LoadScript`; `OpenURL`/`DialURL` parse single-string URLs.
  Read-only streams are `iter.Seq2[T, error]` (`ScanKeys`, `SScan`, `HScan`, `ZScan`, `Monitor`); interactive Pub/Sub is `Subscription` (confirming `Subscribe`/`Unsubscribe` before returning). (1, 4, 5, ties)

## Architecture & Engineering Bar

- **Shapes & symmetry**: `ctx context.Context` first on all I/O methods; scoped resources use callbacks; options are `WithX` with documented defaults and compile-time stratification (`ConnOption ⊂ DialOption ⊂ Option`, `ScanOption ⊂ ScanKeysOption`).
  `Client` and `Conn` share identical signatures on all command methods, `LoadScript`, `ScanPage`, `Pipeline`, `Tx`, `Watch`, and `Scan*` iterators (`WithConn`, `Subscribe`, `PSubscribe`, `Monitor` are `Client`-only).
  `Client` is concurrency-safe; `Conn`, `Pipeline`, `Tx`, `Reply` are single-goroutine; `Subscription` allows concurrent `Close` only.
- **Allocation contract** (under a cancelable `ctx` with deadline, inline non-blocking `Cmd`, reply <= 64KB, <= 1024 top-level / <= 4096 nested array elements; asserted in count and bytes by tests):
  - **0 allocs/op**: `Exec`, `OK`, `Int`, `Int64`, `Float64`, `Bool`, `AppendBytes`, `WithReply` + `RawBytes`, `Scan` / `Pipeline.RecvScan` into numeric/bool (`T` or `Optional[T]`) or reused `*[]byte`, pooled `Pipeline`, `Tx`, `WithConn`, `Subscription.ReceiveReply`.
  - **1 alloc/op**: `String`, `Bytes` (returned value only), `Subscription.Receive` on a named channel (payload only).
  - Kept/interface-passed `Command`, `Command.Blocking()` watch, and `Subscription` switching `ctx` allocate as expected.
- **Safety & portability**: race-free, `GOARCH=386`-safe, RESP2 bounds (512MB bulk/line, 512M array elements, 64 nesting depth), idempotent `Close()` without flushing unsent commands.
- **Live tests**: named `TestRedis<Topic>` (and no other test begins with `TestRedis`); skip when `127.0.0.1:6379` is unreachable unless `REDISGO_REQUIRE_REDIS` is set; touch only `redisgo:ci:<topic>:<unique>` keys and clean them up; never mutate global server state.
- **No compatibility baseline yet**: change or remove exported API freely without deprecation shims or `!` markers.

## Verification Checklist

Run before finishing any code change:

```sh
gofmt -l .                                         # must produce no output
go vet ./...
GOOS=linux GOARCH=386 go vet ./...                 # CI also runs `GOARCH=386 go test -count=1 -timeout 5m ./...` on Linux
go test -race -count=1 -timeout 5m ./...
REDISGO_REQUIRE_REDIS=1 go test -run '^TestRedis' -count=1 -timeout 3m ./...   # needs Redis at 127.0.0.1:6379
go test -run '^$' -bench . -benchtime=1x -timeout 5m ./...
```

- Root `go.mod` must have no `require` entries.
- If `127.0.0.1:6379` is not running and `redis-server` is installed, start `redis-server --port 6379 --bind 127.0.0.1 --save '' --appendonly no` for the run and stop it afterwards; never install one.
- On hot-path changes, compare 6 alternating runs (`-benchmem -benchtime=200ms`) of `old.test` (parent commit) vs `new.test` from the root package (regression = fastest new > slowest old, or any `allocs/op` rise) and re-check `go -C benchmarks test -run '^$' -bench . -benchmem -benchtime=500ms -count=3 -timeout 20m .` against `benchmarks/README.md`.
- On exported API or `benchmarks/` changes, also run `go -C benchmarks vet ./...`, `go -C benchmarks test -race -v -timeout 5m ./...`, `go -C benchmarks test -run '^$' -bench . -benchtime=1x -timeout 5m .`, and keep `README.md` in sync with `Example` tests.

## Commit Message Convention

[Conventional Commits](https://www.conventionalcommits.org/): `<type>(<scope>): <imperative summary>`

- **Header**: <= 72 chars, imperative mood, lowercase first word (keep identifier/command casing), no trailing period, specific.
- **Scope**: `client`, `conn`, `pool`, `buffer`, `command`, `reply`, `scan`, `pipeline`, `tx`, `dial`, `script`, `options`, `pubsub`, `redistest`, `readme`, `agents`, `benchmarks`, `ci` (never repeat type; omit if cross-cutting).
- **Types**: `feat`, `fix`, `perf`, `refactor`, `test`, `docs`, `bench`, `chore`.
- **Body**: wrap at 72 chars; required for multi-change commits and hot-path benchmark numbers.
- **Hygiene**: keep commits few, logically grouped, and bisectable (each passes the checklist); squash WIP/fixup commits.
