# Benchmarks

Comparative benchmark suite for [`redisgo`](../README.md) against `redigo`, `go-redis/v9`, and `rueidis` across 10 representative Redis workloads. This suite lives in its own Go sub-module (`benchmarks/`) so the root `redisgo` module remains zero-dependency.

## Environment & Tested Clients

The tables below are the measurements published at `214a5e4`, not a run of the current checkout.
In particular, those `Tx` measurements predate the separate `MULTI` confirmation that prevents writes outside a rejected transaction.
Use the commands below to measure the current implementation on your machine.

- **Go**: `go1.26.11` (`darwin/arm64`)
- **CPU**: Apple M5 Max (`GOMAXPROCS=18`)
- **Commands**:
  - In-memory mock: `go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .`
  - Loopback TCP mock: `MOCK_TCP=1 go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .`
- **GC Ballast**: `100 MiB` pointer-free ballast (`BENCH_BALLAST_MB=100`, default; set `0` to disable)
- **Aggregation**: Median of 3 runs per sub-benchmark

| Client | Module | Version | Protocol | Transport / Pool Model |
| :--- | :--- | :--- | :--- | :--- |
| `redisgo` | `github.com/xiaost/redisgo` | local (`..`) | RESP2 | Connection pool (`MaxIdle`/`MaxActive = 64`), 2 KB→64 KB reusable read buffer |
| `redigo` | `github.com/gomodule/redigo` | `v1.9.3` | RESP2 | Connection pool (`MaxIdle`/`MaxActive = 64`), fixed 4 KB `bufio.Reader` |
| `go-redis` | `github.com/redis/go-redis/v9` | `v9.24.1` | RESP3 | Connection pool (`PoolSize = 64`), fixed 32 KB `bufio.Reader` |
| `rueidis` | `github.com/redis/rueidis` | `v1.0.80` | RESP3 | Multiplexed auto-pipelining (4 wires, fixed 512 KB `bufio.Reader`, `DisableCache: true`) |

## Methodology & Fairness Controls

- **Three transport modes**:
  1. **In-memory RESP2/RESP3 mock (default)**: [`mockConn`](mock.go) is a zero-allocation, full-duplex in-memory `net.Conn` (verified by `TestMockConnZeroAlloc`) that parses incoming RESP commands 1-to-1 outside the mutex and copies immutable replies outside the mutex, so concurrent reader/writer goroutines (such as `rueidis`) never block each other. This isolates pure client-side CPU and allocation overhead.
  2. **Loopback TCP mock (`MOCK_TCP=1`)**: Runs the exact same RESP2/RESP3 mock protocol over real `127.0.0.1` loopback TCP sockets (`TCP_NODELAY`, zero external Redis dependency), capturing real kernel `read`/`write` syscall costs, socket buffering, and implicit auto-pipelining coalescing.
  3. **Live Redis (`REDIS_ADDR=127.0.0.1:6379`)**: Connects all four clients to a live Redis instance, seeds benchmark keys automatically, and keeps each client's default timeouts (`redisgo`: 30 s read/write, `redigo`: none, `go-redis`: 5 s read/write, `rueidis`: 10 s `ConnWriteTimeout`).
- **I/O call metrics (`reads/op`, `writes/op`)**: Every connection records per-connection `Read` and `Write` calls on padded cache lines (zero contention, zero allocations) and reports them via `b.ReportMetric`. This exposes extra read syscalls (e.g., `redigo`'s `3.00 reads/op` on 16 KB) and auto-pipelining coalescing (e.g., `rueidis`'s `0.32–0.47 reads/op` under concurrency) directly alongside latency.
- **100 MiB GC ballast**: `TestMain` retains a `100 MiB` pointer-free slice (`runtime.GC()` before the first benchmark) when `-bench` is active so every client faces the same Go GC target (`~200 MiB` under default `GOGC=100`), matching a realistic service heap. Without a ballast, clients with large pre-allocated buffers (e.g., `rueidis`'s ~7–8 MB live heap) push `next_gc` ~4× higher than lightweight clients (~1 MB, hitting Go's 4 MB floor) and trigger ~2.8× fewer GC cycles on large-value benchmarks. Set `BENCH_BALLAST_MB=0` to compare without ballast.
- **Fair steady-state setup**:
  - Pooled clients use pool size `64` and disable per-command deadlines in mock modes; `go-redis` disables enterprise maintenance notifications (`ModeDisabled`).
  - `rueidis` runs with `DisableCache: true` and `ForceSingleClient: true` (keeping its default 4 multiplexed wires, all pre-warmed prior to timing).
  - Every sub-benchmark performs a warmup call before `for b.Loop()` (and a parallel warmup before `b.ResetTimer()` in `ParallelGet`).
  - Primary `redisgo` rows use safe copying getters (`String`, `Bytes`, `StringMap`, `Scan`); explicit zero-alloc escape hatches (`redisgo-append`, `redisgo-zerocopy`) are shown separately.

## Results: In-Memory Mock (Client CPU & Allocation Overhead)

Median of 3 runs (`100 MiB` GC ballast, `GOMAXPROCS=18`). `R/W` shows `reads/op` and `writes/op`.

### Single-Key Operations

| Scenario | Client | Latency (ns/op) | I/O (R / W) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `Set` (`SET k v EX 60`) | `redisgo` | **152.4** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 230.0 | 1.00 / 1.00 | 88 | 2 |
| | `go-redis` | 469.5 | 1.00 / 1.00 | 242 | 4 |
| | `rueidis` | 246.6 | 1.00 / 1.00 | **0** | **0** |
| `GetString` (`GET` 100 B) | `redisgo` (`String`) | 129.0 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-append` (`AppendBytes`) | **119.4** | 1.00 / 1.00 | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | 130.2 | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 219.3 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 423.8 | 1.00 / 1.00 | 288 | 3 |
| | `rueidis` | 224.7 | 1.00 / 1.00 | 112 | 1 |
| `GetLarge16KB` (`GET` 16 KB) | `redisgo-bytes` (`Bytes`) | 926.9 | 1.00 / 1.00 | 16,384 | 1 |
| | `redisgo-append` (`AppendBytes`) | 431.6 | 1.00 / 1.00 | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | **280.1** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 837.9 | **3.00** / 1.00 | 16,448 | 4 |
| | `go-redis` | 1,133 | 1.00 / 1.00 | 18,608 | 3 |
| | `rueidis` | 1,059 | 1.00 / 1.00 | 16,384 | 1 |
| `Incr` (`INCR` counter) | `redisgo` | **123.1** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 186.5 | 1.00 / 1.00 | 40 | 2 |
| | `go-redis` | 403.0 | 1.00 / 1.00 | 160 | 2 |
| | `rueidis` | 209.2 | 1.00 / 1.00 | **0** | **0** |

### Multi-Key & Hash Operations

| Scenario | Client | Latency (ns/op) | I/O (R / W) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `MGet5` (`MGET` 5 keys, 1 nil) | `redisgo` | **283.3** | 1.00 / 1.00 | **160** | **2** |
| | `redigo` | 389.6 | 1.00 / 1.00 | 256 | 11 |
| | `go-redis` | 666.0 | 1.00 / 1.00 | 528 | 16 |
| | `rueidis` | 388.0 | 1.00 / 1.00 | 240 | 5 |
| `HGetAll10` (`HGETALL` 10 fields) | `redisgo` | **670.1** | 1.00 / 1.00 | **904** | **5** |
| | `redigo` | 1,166 | 1.00 / 1.00 | 2,008 | 68 |
| | `go-redis` | 1,026 | 1.00 / 1.00 | 1,224 | 26 |
| | `rueidis` | 876.7 | 1.00 / 1.00 | 1,800 | 25 |
| `HMGetScan` (4 typed fields) | `redisgo` | **268.8** | 1.00 / 1.00 | **5** | **1** |
| | `redigo` | 474.2 | 1.00 / 1.00 | 352 | 18 |
| | `go-redis` | 808.0 | 1.00 / 1.00 | 520 | 17 |
| | `rueidis` | 401.7 | 1.00 / 1.00 | 176 | 5 |

### Pipelining, Transactions & Concurrency

| Scenario | Client | Latency (ns/op) | I/O (R / W) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `Pipeline10` (10× `SET`) | `redisgo` | **817.8** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 1,068 | 1.00 / 1.00 | 344 | 11 |
| | `go-redis` | 2,026 | 1.00 / 1.00 | 3,044 | 51 |
| | `rueidis` | 1,268 | 1.00 / 1.00 | 608 | 3 |
| `Tx` (`MULTI` / 2× `INCR` / `EXEC`) | `redisgo` | **343.5** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 436.6 | 1.00 / 1.00 | 176 | 10 |
| | `go-redis` | 937.2 | 1.00 / 1.00 | 928 | 22 |
| | `rueidis` | 584.0 | 1.00 / 1.00 | 432 | 8 |
| `ParallelGet` (100 B, 18 goroutines) | `redisgo` (`String`) | 309.0 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-zerocopy` (`WithReply`) | **303.1** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 605.6 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 809.2 | 1.00 / 1.00 | 289 | 3 |
| | `rueidis` | 326.6 | **0.47 / 0.67** | 112 | 1 |

## Results: Loopback TCP Mock (`MOCK_TCP=1`, Real Kernel Syscalls)

Real `127.0.0.1` loopback TCP (`100 MiB` GC ballast, median of 3 runs). Single-key serial commands (`Set`, `GetString`, `MGet5`, `HMGetScan`) all sit near the ~14.7–15.5 µs macOS loopback RTT floor; the table below highlights the scenarios where I/O syscall count, allocation cost, and concurrency architecture materially diverge:

| Scenario | Client | Latency (ns/op) | I/O (R / W) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `GetLarge16KB` (`GET` 16 KB) | `redisgo-bytes` (`Bytes`) | 16,129 | 1.00 / 1.00 | 16,384 | 1 |
| | `redisgo-append` (`AppendBytes`) | 14,748 | 1.00 / 1.00 | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | **14,504** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 16,395 | **3.00** / 1.00 | 16,448 | 4 |
| | `go-redis` | 17,700 | 1.00 / 1.00 | 18,608 | 3 |
| | `rueidis` | 18,475 | 1.00 / 1.00 | 16,384 | 1 |
| `HGetAll10` (`HGETALL` 10 fields) | `redisgo` | **15,133** | 1.00 / 1.00 | **904** | **5** |
| | `redigo` | 15,952 | 1.00 / 1.00 | 2,008 | 68 |
| | `go-redis` | 15,775 | 1.00 / 1.00 | 1,224 | 26 |
| | `rueidis` | 15,553 | 1.00 / 1.00 | 1,800 | 25 |
| `Pipeline10` (10× `SET`) | `redisgo` | **14,458** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 15,075 | 1.00 / 1.00 | 344 | 11 |
| | `go-redis` | 18,049 | 1.00 / 1.00 | 3,044 | 51 |
| | `rueidis` | 15,442 | 1.00 / 1.00 | 608 | 3 |
| `Tx` (`MULTI` / 2× `INCR` / `EXEC`) | `redisgo` | 14,993 | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | **14,985** | 1.00 / 1.00 | 176 | 10 |
| | `go-redis` | 19,162 | 1.00 / 1.00 | 928 | 22 |
| | `rueidis` | 17,042 | 1.00 / 1.00 | 432 | 8 |
| `ParallelGet` (100 B, 18 goroutines) | `redisgo` (`String`) | 9,436 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-zerocopy` (`WithReply`) | 9,455 | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 9,525 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 9,469 | 1.00 / 1.00 | 288 | 3 |
| | `rueidis` | **3,947** | **0.32 / 0.82** | 112 | 1 |

## Analysis Highlights

- **Lowest client CPU & allocation overhead**: In memory, `redisgo` is **1.5–1.7×** faster than `redigo`, **1.6–1.7×** faster than `rueidis`, and **3.1–3.3×** faster than `go-redis` on `Set`/`GetString`/`Incr`, with **0 allocs** on `Set`, `Incr`, `Pipeline10`, and `Tx`, and minimal allocations on `MGet5` (2 vs. 5–16), `HGetAll10` (5 vs. 25–68), and `HMGetScan` (1 alloc / 5 B vs. 5–18 allocs / 176–520 B).
- **Large 16 KB payloads (in-memory vs. real TCP)**: On the zero-syscall in-memory mock, `redigo` (`837.9 ns/op`) saves a 12 KB copy by bypassing its fixed 4 KB `bufio.Reader` across **3.00 `reads/op`**. Over real loopback TCP (`MOCK_TCP=1`), those 2 extra `read()` syscalls flip the result: `redisgo-bytes` (**16,129 ns/op**, `1.00 reads/op`, 1 alloc) beats `redigo` (`16,395 ns/op`), `go-redis` (`17,700 ns/op`), and `rueidis` (`18,475 ns/op`). With `AppendBytes` (`431.6 ns` mock / `14,748 ns` TCP) or `WithReply` + `RawBytes` (`280.1 ns` mock / `14,504 ns` TCP), `redisgo` drops to **0 B / 0 allocs**. For payloads `> 64 KB`, `redisgo`'s `Bytes`/`String`/`AppendBytes` read directly into the destination buffer to avoid oversized temporary read buffers.
- **High concurrency (`ParallelGet`)**: On the in-memory mock, `redisgo` (`309.0 ns/op`, `303.1 ns/op` zero-copy) stays fastest. Over real TCP (`MOCK_TCP=1`), `rueidis`'s implicit auto-pipelining coalesces concurrent single-key calls into **`0.32 reads/op`** and reaches **3,947 ns/op** (**2.4×** faster than all three non-pipelined pool clients at ~9.4–9.5 µs), while `redisgo` remains the lowest-allocation pooled client (`0–1 allocs/op`) and offers 0-alloc explicit `Pipeline` batching (`14.5 µs` for 10 commands = **1.45 µs/cmd**).

## How to Run

Run compatibility and zero-allocation mock verification tests:

```sh
go -C benchmarks test -race -v ./...
```

Run the full 10-scenario suite (in-memory mock, 100 MiB GC ballast):

```sh
go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .
```

Run over real loopback TCP sockets (zero external Redis required):

```sh
MOCK_TCP=1 go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .
```

Run a single scenario or single client:

```sh
go -C benchmarks test -run='^$' -bench='^BenchmarkHMGetScan$' -benchmem -count=3 -benchtime=500ms .
go -C benchmarks test -run='^$' -bench='/redisgo' -benchmem -count=3 -benchtime=500ms .
```

Run against a live Redis server:

```sh
REDIS_ADDR=127.0.0.1:6379 go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .
```

Disable or customize the default 100 MiB GC ballast via `BENCH_BALLAST_MB`:

```sh
BENCH_BALLAST_MB=0 go -C benchmarks test -run='^$' -bench='^BenchmarkGetLarge16KB$' -benchmem .
```
