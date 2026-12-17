# AGENTS.md

`redisgo` is a lean, high-performance RESP2 Redis client for Go, written for AI-agent callers: one server, protocol-focused, and zero external dependencies in the root module (including `redistest`).
Comparative benchmarks live in the standalone `benchmarks/` sub-module.

## Charter

Every caller and maintainer is an AI agent: typing costs it nothing, it does not notice silent bugs, and invariants live in tests rather than memory.

The library makes three co-equal promises:
- **Correct**: a call that compiles does what it reads as at the RESP2 protocol level, or fails and says what to write instead.
- **Fast**: the call an agent writes first is the fast one, and hot paths do not allocate.
- **Testable**: callers verify exact emitted wire commands and simulate any Redis reply in memory, with no server and zero production overhead.

### Scope

- Protocol-level RESP2 client for one Redis server; no command catalog, no per-command syntax/unit checker, no logging/metrics hooks, no caching, no struct mapping, no auto-resubscribe, no Cluster (`MOVED`/`ASK`), no Sentinel, no RESP3.
- Construct Redis command syntax only for protocol and lifecycle features (handshakes, health checks, `Tx`/`Watch`, Pub/Sub, `MONITOR`, `Script`, and `SCAN` iterators).
- Beyond those, inspect only the four closed case-insensitive wire-text command lists in `control.go`, `errors.go`, and `redis.go` (unsupported protocols, dedicated APIs, connection-state/dependent commands, and script/function nil); send every other command on the wire as written.
- Add a feature only for a job the present API cannot do, never because another client has it.
- No compatibility baseline yet: change or remove exported API freely without deprecation shims or `!` markers.

### Principles

In order of weight (earlier wins on conflict):

1. **Never silently wrong.**
   - Never guess, round, truncate, convert implicitly, drop, or retry a command (not even after a write fails on a dead pooled connection).
   - No false friends with Redis, the Go stdlib, or go-redis: mismatches must fail to compile or fail on the first call without a server.
   - No lost errors: discarded replies return the first error in order (including errors nested in arrays and unread callback replies); `func(*Reply) error` callbacks own their reply.
2. **Fail at the earliest point within protocol scope.**
   - Validate framing, closed argument types, `Seconds`/`Milliseconds`, command-name whitespace/control bytes, RESP2 bounds, control lists, `Command.Blocking()`, options/URLs, and `Scan` destinations before borrowing a connection or doing I/O.
   - Leave business command syntax, option names, argument order, and command-specific semantics to Redis and `redistest` tests.
3. **Safe without care.**
   - The library owns connection lifecycles (callers close only `Client`, `Conn`, and `Subscription`), returned values are caller-owned (buffer memory is exposed only inside `func(*Reply) error` via `RawBytes`/`Array`), and callback panics pass through after closing lent or dirty connections (never `recover`).
   - Keep operations race-free, RESP2-bounded, idempotent in `Close()` without flushing unsent commands, and compliant with zero/nil rules (`zero_test.go`).
4. **Fast and testable.**
   - Preserve `alloc_test.go` (0 allocs on non-copying hot paths; 1 alloc for owned `String`/`Bytes`/`Subscription.Receive`); never add escaping `any`/reflection, hot-path mock hooks, unbounded buffer growth, or cross-goroutine batching (`Pipeline` is explicit).
   - Hot-path regressions without a principle 1–3 reason are forbidden, and `benchmarks/README.md` must add no new scenario where another client leads.
   - `redistest` plugs in at `WithNetDialer` over buffered in-memory `net.Conn`s (not `net.Pipe`) with zero production overhead.
5. **One way, few rules.**
   - One API per job (`Command` everywhere, `Pipeline`, `Tx`/`Watch`, `redistest.NewServer`); add a second API only for a measured speed gain opted into by name (`AppendBytes`, `WithReply`).
   - Ties follow: Redis docs -> Go stdlib (`context` first, `errors.Is`, `iter.Seq2`, `database/sql` for `Scan`, `httptest` for `redistest`) -> go-redis -> existing names (`WithMaxX`, `ErrX`, `RecvX`).

### Key Trade-offs & Contracts

- **Blocking, cancellation & Keepalive**: non-blocking calls check `ctx.Err()` before I/O and bound reads/writes by `min(ctx.Deadline(), timeout)` without `AfterFunc` (canceling `ctx` does not interrupt an in-flight non-blocking read/write).
  `Command.Blocking()` skips `WithReadTimeout` until the first reply byte, watches `ctx.Done()` and `Client.Close()`, refuses an unending `ctx`, and is refused in `Pipeline`/`Tx`.
  The default TCP dialer enables Keepalive (`15s` idle / `5s` interval / `3` probes) as a dead-peer backstop.
- **Transactions**: `Tx` sends `MULTI` lazily and waits for `MULTI`'s `+OK` before writing queued commands and `EXEC` (principle 1 over principle 4; the second round trip is intentional).
- **Nil replies**: top-level nil returns `ErrNil` from `Exec` (except script/function commands), getters (except `OK` -> `false`), and `Scan` (except sole `*Optional[T]`); discarded batch replies ignore nil.
- **Errors**: refusals return `ErrInvalidArgument` before I/O with actionable hints (`hints_test.go`); mismatches return `ErrTypeMismatch` naming what was asked and what arrived; never echo keys, values, replies, or credentials (`marker_test.go`).
  Pass through `RedisError` (redacting echoed `AUTH` handshake args), network errors, and `ctx` errors; a non-blocking `WithReadTimeout` error wraps `os.ErrDeadlineExceeded` (not `ErrInvalidArgument`) with a conditional `Command.Blocking` note.
- **Symmetry & godoc**: `Client` and `Conn` stay signature-aligned (`methodnames_test.go`); godoc states units, defaults, zero/nil behavior, ownership, errors, and paired-API choice, backed by `Example` tests (`readme_test.go`).
- **Live tests**: named `TestRedis<Topic>` (and no other test starts with `TestRedis`), skip when `127.0.0.1:6379` is unreachable unless `REDISGO_REQUIRE_REDIS` is set, touch only `redisgo:ci:<topic>:<unique>` keys and clean them up, and never mutate global server state.

## Verification Checklist

Run before finishing any code change:

```sh
gofmt -l .                                         # must produce no output
go vet ./...
go test -race -count=1 -timeout 5m ./...
REDISGO_REQUIRE_REDIS=1 go test -run '^TestRedis' -count=1 -timeout 3m ./...   # needs Redis at 127.0.0.1:6379
go test -run '^$' -bench . -benchtime=1x -timeout 5m ./...
```

- If `127.0.0.1:6379` is not running and `redis-server` is installed, start `redis-server --port 6379 --bind 127.0.0.1 --save '' --appendonly no` for the run and stop it afterwards; never install one.
- On hot-path changes (command building, encoding, buffering, reply parsing, pooling, getters, `Scan`, `Pipeline`, `Tx`, `Subscription.Receive`), compare 6 alternating runs (`-benchmem -benchtime=200ms`) of `old.test` (parent commit) vs `new.test` from the root package (regression = fastest new > slowest old, or any `allocs/op` rise) and re-check `go -C benchmarks test -run '^$' -bench . -benchmem -benchtime=500ms -count=3 -timeout 20m .` against `benchmarks/README.md`.
- On exported API or `benchmarks/` changes, also run `go -C benchmarks vet ./...`, `go -C benchmarks test -race -v -timeout 5m ./...`, `go -C benchmarks test -run '^$' -bench . -benchtime=1x -timeout 5m .`, and keep `README.md` in sync with `Example` tests.

## Commit Message Convention

Use [Conventional Commits](https://www.conventionalcommits.org/) (`<type>(<scope>): <imperative summary>`): header <= 72 chars without trailing period; wrap body at 72 chars and include hot-path benchmark numbers when applicable; keep commits few, logically grouped, and bisectable.
