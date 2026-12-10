# AGENTS.md

`redisgo` is a high-performance Redis client for Go whose root module uses Go stdlib only (**zero external dependencies**); comparative benchmarks live in the standalone `benchmarks/` sub-module.

## Core Principle: Balance UX & Performance

- **Ergonomics and safety by default**: Never trade developer ergonomics or safety for micro-optimizations. Avoid footguns such as manual `Free()`, silent buffer aliasing across calls, confusing timeout precedence, or leaked/poisoned pool connections. Default getters (`String`, `Bytes`, `Strings`, `Scan`) return safe owned copies, and callback helpers (`Pipeline`, `Tx`, `Watch`, `WithConn`) acquire and release pooled connections automatically, including on panic.
- **Protect hot-path performance and allocation contracts**: Never sacrifice hot-path throughput or allocation budgets for implementation convenience. Avoid `any`/reflection heap escapes on hot paths, reuse connection read/write buffers without unbounded growth, and preserve the measured root `bench_test.go` contract:
  - **0 allocs/op**: `Exec`, `OK`, `Int64`, `Float64`, `Bool`, `AppendBytes`, `WithReply`+`RawBytes`, `Conn.Scan`/`Client.Scan`/`Pipeline.RecvScan` (scalar/reused-slice targets), and pooled `Pipeline`, `Tx`, `WithConn`.
  - **1 alloc/op**: `String` and `Bytes` (the returned value only), and `Subscription.Receive` on a channel (the payload only).
  - Any `allocs/op` increase in root `bench_test.go` requires explicit justification in the commit body.
- **Safe defaults + scoped zero-copy escape hatches**: Expose zero-alloc/zero-copy paths (`AppendBytes`, `WithReply`/`RecvReply` + `RawBytes`, `Scan`/`Pipeline.RecvScan`/`Tx.ExecScan` with pre-allocated slices or `Optional[T]`) whose lifetimes are bounded by lexical scope rather than manual lifecycle calls.
- **Say when to use which**: Where one job has both a convenient API and a faster one (`Bytes` vs `AppendBytes`, `Strings` vs `WithReply`, `Tx.ExecScan` vs `Tx.ExecReply`, `WithMaxIdleTime` vs `WithHealthCheck`), the doc comment of each names the other and says when to use which.

## Architecture & Engineering Bar

- **`Client` / `Conn` API symmetry**: Every command getter, `Run`, `Scan`, `WithReply`, `LoadScript`, `ScanPage`, `Tx`, and the `*Scan` iterators share identical signatures on `Client` and `Conn` (`ctx context.Context` first). Pool-scoped helpers (`Client.Pipeline(ctx, fn)` vs `Conn.Pipeline(ctx)`, plus `Client.Watch` and `Client.WithConn`) differ only where pool vs. connection lifetime requires.
  `Client.Subscribe`/`PSubscribe` are `Client`-only: a `Subscription` owns a connection outside the pool.
- **Compile-time stratified options**: Preserve `ConnOption ⊂ DialOption ⊂ Option` so out-of-scope options (e.g., `WithMaxActive` on `NewConn`, `WithPassword` on `Client.Dial`) fail at compile time.
- **Safety, concurrency & 32-bit portability**:
  - Guard against `nil` receivers, `nil` options, panics inside user callbacks, data races, and 32-bit `int`/atomic alignment assumptions (`GOARCH=386`).
  - Enforce RESP protocol bounds (512MB max bulk/array size, max array nesting depth 64) and close pooled connections whose session state was altered (`SELECT`, `AUTH`, `HELLO`, `SUBSCRIBE`, `MONITOR`, unfinished `MULTI`/`WATCH`, etc.).
  - Keep `Close()` idempotent without flushing unsent buffered commands, and honor `ctx.Deadline()` consistently across pool waits and I/O.
    Canceling `ctx` ends pool waits, the wait for the reply to a blocking command, and `Subscription.Receive`.
- **Regression tests**: Every bug fix or protocol edge case must include a focused regression test in the same `fix` commit.
- **Compatibility baseline is the latest release tag**: Exported API added after that tag is unreleased.
  Change or remove it freely, with no `!` / `BREAKING CHANGE` marker, deprecation path, or migration notes.
  Release notes cover the diff between two tags only, so API added and removed in between is not mentioned.

## Verification Checklist

Run before finishing any code change:

```sh
gofmt -l .                                         # must produce no output
go vet ./...
GOOS=linux GOARCH=386 go vet ./...                 # CI also runs `GOARCH=386 go test -count=1 ./...` on Linux (darwin/386 is unsupported)
go test -race -count=1 ./...
go test -run '^TestRedis$' -v -count=1 .           # requires local Redis at 127.0.0.1:6379; required in CI
go test -run '^$' -bench . -benchtime=1x ./...
```

- Confirm root `go.mod` has no `require` entries.
- When modifying hot paths (encoding, buffering, reply parsing, pooling, `Scan`, `Pipeline`, `Tx`), run `go test -run '^$' -bench . -benchmem -count=3 ./...` (and `go -C benchmarks test -run '^$' -bench . -benchmem -count=3 .` when relevant) against the baseline to verify no latency or `allocs/op` regressions.
- When modifying `benchmarks/`, also run `go -C benchmarks vet ./...`, `go -C benchmarks test -race -v ./...`, and `go -C benchmarks test -run '^$' -bench . -benchtime=1x .`.

## Commit Message Convention

Use [Conventional Commits](https://www.conventionalcommits.org/):

```text
<type>(<scope>): <imperative summary>
```

- **Header**: ≤ 72 chars (including `<type>(<scope>): `), imperative mood (`add`, `fix`, `reduce` — not `added`/`fixes`), lowercase first word while preserving exact casing of identifiers and Redis commands, no trailing period, and specific (avoid vague titles like `update README` or `fix bug`).
- **Scope**: Names the area touched (e.g., `client`, `conn`, `pool`, `buffer`, `command`, `reply`, `scan`, `pipeline`, `tx`, `dial`, `script`, `options`, `readme`, `agents`, `benchmarks`, `ci`). Never duplicate the type as the scope (use `bench(benchmarks):` or `bench:`, never `bench(bench):`; use `chore(ci):` for CI). For multi-area commits, use the dominant scope or omit `(<scope>)` if cross-cutting.
- **Allowed types**:
  - `feat` — new public API or capability
  - `fix` — bug fix or safety/protocol hardening (includes its regression test)
  - `perf` — latency or allocation optimization preserving semantics (cite before/after `ns/op` and `allocs/op` in body)
  - `refactor` — internal restructuring without behavior or perf change
  - `test` — standalone test additions or test-only refactors
  - `docs` — documentation (`README.md`, `AGENTS.md`, godoc)
  - `bench` — benchmark suite changes (`bench_test.go`, `benchmarks/`)
  - `chore` — CI, build, or repository maintenance
- **Body & footers**: Optional except for `perf` metrics or justified `allocs/op` increases; wrap at 72 chars and explain *why* and UX/performance trade-offs. Mark breaking changes to released public API with `!` after type/scope and/or a `BREAKING CHANGE: <details>` footer.
- **History hygiene**: Keep each commit focused on one logical change and bisectable (passes the checklist on its own). Squash WIP, review-fixup, and format-only follow-ups into the commit they amend.
- **Examples**:

```text
fix(pipeline): salvage pooled conn on non-fatal error after flush
perf(reply): pack small scan strings into 4KB chunks
feat(tx): add Watch helper with automatic UNWATCH on early return
feat(conn)!: take ctx first in Send
docs(readme): update 4-client benchmark table and link full report
```
