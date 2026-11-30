# Benchmarks

Comparative benchmark suite for [`redisgo`](../README.md) against `redigo`, `go-redis/v9`, and `rueidis` across 10 representative Redis workloads. This suite lives in its own Go sub-module (`benchmarks/`) so the root `redisgo` module remains zero-dependency.

## Environment & Tested Clients

- **Go**: `go1.26.11` (`darwin/arm64`)
- **CPU**: Apple M5 Max (`GOMAXPROCS=18`)
- **Command**: `go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .`
- **Aggregation**: Median of 3 runs per sub-benchmark

| Client | Module | Version | Protocol | Transport / Pool Model |
| :--- | :--- | :--- | :--- | :--- |
| `redisgo` | `github.com/xiaost/redisgo` | local (`..`) | RESP2 | Connection pool (`MaxIdle`/`MaxActive = 64`) |
| `redigo` | `github.com/gomodule/redigo` | `v1.9.3` | RESP2 | Connection pool (`MaxIdle`/`MaxActive = 64`) |
| `go-redis` | `github.com/redis/go-redis/v9` | `v9.24.1` | RESP3 | Connection pool (`PoolSize = 64`) |
| `rueidis` | `github.com/redis/rueidis` | `v1.0.80` | RESP3 | Multiplexed auto-pipelining (4 wires, `DisableCache: true`) |

## Methodology

- **In-memory RESP2/RESP3 mock (default)**: [`mockConn`](mock.go) is a streaming, zero-allocation in-memory `net.Conn` (verified by `TestMockConnZeroAlloc`) that parses every incoming RESP command 1-to-1 and enqueues pre-encoded RESP2 or RESP3 replies (`HELLO 3` switches to RESP3 maps and nulls). This isolates client-side CPU and allocation overhead — encoding, pooling/multiplexing, buffering, and reply decoding — without kernel TCP or Redis server jitter.
- **Real Redis mode (`REDIS_ADDR`)**: Setting `REDIS_ADDR=127.0.0.1:6379` runs every client over real TCP sockets against a live Redis instance and seeds benchmark keys automatically before measuring. Unlike mock mode, real-Redis mode keeps each client's default timeouts (`redisgo`: 30 s read/write, `redigo`: none, `go-redis`: 5 s read/write, `rueidis`: 10 s `ConnWriteTimeout`).
- **Fair steady-state setup**:
  - All pooled clients (`redisgo`, `redigo`, `go-redis`) use pool size `64` and disable per-command deadlines in mock mode; `go-redis` disables enterprise maintenance notifications (`ModeDisabled`).
  - `rueidis` runs with `DisableCache: true` (measuring wire round-trips rather than client-side cache hits) and `ForceSingleClient: true` (keeping its default `PipelineMultiplex=2` => 4 multiplexed wires), with all 4 wires pre-warmed prior to timing.
  - Every sub-benchmark performs a warmup call before `for b.Loop()` (and a parallel warmup before `b.ResetTimer()` in `ParallelGet`) so one-time buffer growth and lazy connection setup do not skew steady-state numbers.
  - Primary `redisgo` rows use safe copying getters (`String`, `Bytes`, `StringMap`, `Scan` into fresh values) matching the other clients; explicit zero-alloc escape hatches (`redisgo-append` via `AppendBytes`, `redisgo-zerocopy` via `WithReply` + `RawBytes`) are listed separately.
- **Mock vs. real network note**: Removing network RTT highlights pure client CPU/memory efficiency. Over real TCP, network latency dominates single-command RTT, and under high concurrency `rueidis`'s implicit auto-pipelining can batch concurrent calls into fewer syscalls than non-pipelined pool requests.

## Results (In-Memory Mock, Median of 3 Runs)

### Single-Key Operations

| Scenario | Client | Latency (ns/op) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | ---: | ---: |
| `Set` (`SET k v EX 60`) | `redisgo` | **121.2** | **0** | **0** |
| | `redigo` | 208.0 | 88 | 2 |
| | `go-redis` | 481.8 | 242 | 4 |
| | `rueidis` | 222.3 | **0** | **0** |
| `GetString` (`GET` 100 B) | `redisgo` (`String`) | 102.1 | 112 | 1 |
| | `redisgo-append` (`AppendBytes`) | **92.04** | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | 93.35 | **0** | **0** |
| | `redigo` | 193.8 | 288 | 5 |
| | `go-redis` | 399.4 | 288 | 3 |
| | `rueidis` | 202.5 | 112 | 1 |
| `GetLarge16KB` (`GET` 16 KB) | `redisgo-bytes` (`Bytes`) | 1,599 | 16,384 | 1 |
| | `redisgo-append` (`AppendBytes`) | 394.0 | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | **243.6** | **0** | **0** |
| | `redigo` | 1,629 | 16,448 | 4 |
| | `go-redis` | 1,925 | 18,608 | 3 |
| | `rueidis` | 1,297 | 16,389 | 1 |
| `Incr` (`INCR` counter) | `redisgo` | **86.83** | **0** | **0** |
| | `redigo` | 157.1 | 40 | 2 |
| | `go-redis` | 379.9 | 160 | 2 |
| | `rueidis` | 184.9 | **0** | **0** |

### Multi-Key & Hash Operations

| Scenario | Client | Latency (ns/op) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | ---: | ---: |
| `MGet5` (`MGET` 5 keys, 1 nil) | `redisgo` | **251.6** | **160** | **2** |
| | `redigo` | 369.5 | 256 | 11 |
| | `go-redis` | 650.6 | 528 | 16 |
| | `rueidis` | 367.7 | 240 | 5 |
| `HGetAll10` (`HGETALL` 10 fields) | `redisgo` | **636.7** | **904** | **5** |
| | `redigo` | 1,149 | 2,008 | 68 |
| | `go-redis` | 1,013 | 1,224 | 26 |
| | `rueidis` | 878.7 | 1,800 | 25 |
| `HMGetScan` (4 typed fields) | `redisgo` | **236.8** | **5** | **1** |
| | `redigo` | 444.4 | 352 | 18 |
| | `go-redis` | 791.9 | 520 | 17 |
| | `rueidis` | 376.0 | 176 | 5 |

### Pipelining, Transactions & Concurrency

| Scenario | Client | Latency (ns/op) | Memory (B/op) | Allocs/op |
| :--- | :--- | ---: | ---: | ---: |
| `Pipeline10` (10× `SET`) | `redisgo` | **749.3** | **0** | **0** |
| | `redigo` | 1,031 | 344 | 11 |
| | `go-redis` | 2,034 | 3,044 | 51 |
| | `rueidis` | 1,250 | 608 | 3 |
| `Tx` (`MULTI` / 2× `INCR` / `EXEC`) | `redisgo` | **290.8** | **0** | **0** |
| | `redigo` | 395.1 | 176 | 10 |
| | `go-redis` | 922.1 | 928 | 22 |
| | `rueidis` | 595.0 | 432 | 8 |
| `ParallelGet` (100 B, 18 goroutines) | `redisgo` (`String`) | 271.5 | 112 | 1 |
| | `redisgo-zerocopy` (`WithReply`) | **243.5** | **0** | **0** |
| | `redigo` | 601.9 | 288 | 5 |
| | `go-redis` | 827.1 | 289 | 3 |
| | `rueidis` | 313.9 | 112 | 1 |

## Analysis Highlights

- **Lowest single-command overhead**: On `Set`, `GetString`, and `Incr`, `redisgo` is **1.7–1.9×** faster than `redigo`, **1.8–2.1×** faster than `rueidis`, and **3.9–4.4×** faster than `go-redis`, matching `rueidis`'s 0-alloc profile on `Set`/`Incr` and 1-alloc profile on `GetString` without goroutine handoff latency.
- **Zero-alloc pipelines and transactions**: `redisgo`'s `Client.Pipeline` and `Client.Tx` reuse per-connection scratch state for **0 B/op, 0 allocs/op**, running **1.4×** faster than `redigo`, **1.7–2.1×** faster than `rueidis`, and **2.7–3.2×** faster than `go-redis` (which allocates 51 and 22 objects per call, respectively).
- **Minimal allocations on structured replies**: Direct reply scanning and string packing cut allocations sharply on `MGet5` (2 vs. 5–16 allocs), `HGetAll10` (5 vs. 25–68 allocs), and `HMGetScan` (1 alloc / 5 B for the `"alice"` string vs. 5–18 allocs / 176–520 B).
- **Large 16 KB payloads**: On the allocating copy path, `rueidis` leads at `1,297 ns/op` (1 alloc) ahead of `redisgo-bytes` (`1,599 ns/op`, 1 alloc — returning a fresh mutable `[]byte` copy), `redigo` (`1,629 ns/op`), and `go-redis` (`1,925 ns/op`). When callers can reuse a buffer (`AppendBytes`, `394.0 ns/op`) or consume bytes inside a callback (`WithReply` + `RawBytes`, `243.6 ns/op`), `redisgo` eliminates the 16 KB allocation entirely (**3.3–5.3×** faster than `rueidis`).
- **Concurrent reads (`ParallelGet`)**: Across 18 goroutines on the in-memory mock, `redisgo` (`271.5 ns/op`, or `243.5 ns/op` zero-copy) stays ahead of `rueidis` (`313.9 ns/op`), `redigo` (`601.9 ns/op`), and `go-redis` (`827.1 ns/op`).

## How to Run

Run compatibility and zero-allocation mock verification tests:

```sh
go -C benchmarks test -race -v ./...
```

Run the full 10-scenario suite (in-memory mock):

```sh
go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .
```

Run a single scenario (for example, `HMGetScan` or `Pipeline10`):

```sh
go -C benchmarks test -run='^$' -bench='^BenchmarkHMGetScan$' -benchmem -count=3 -benchtime=500ms .
```

Run a single client across all scenarios:

```sh
go -C benchmarks test -run='^$' -bench='/redisgo' -benchmem -count=3 -benchtime=500ms .
```

Run against a live Redis server:

```sh
REDIS_ADDR=127.0.0.1:6379 go -C benchmarks test -run='^$' -bench=. -benchmem -count=3 -benchtime=500ms .
```
