# Benchmarks

This module compares [`redisgo`](../README.md) with `redigo`, `go-redis/v9`, and `rueidis` on ten workloads.
It is a module of its own, so that the root module keeps no dependency.

Each client is called as its users call it.
The `redisgo` side builds its commands with `redisgo.Cmd` and `redisgo.Seconds`, and reads replies with the getters that return values the caller owns (`String`, `Bytes`, `StringMap`, `Scan`).
The rows `redisgo-append` and `redisgo-zerocopy` use `AppendBytes` (into a reused buffer) and `WithReply` with `RawBytes` (in place, without a copy), which do not allocate.

## How to run

The module needs the Go of its `go.mod`, 1.26 or later, where the root module needs 1.25.

Run the tests of the suite: each client against the mock, and the mock against allocations.
They also hold the go-redis column of the table "Coming from go-redis" in [README.md](../README.md) to what compiles against the go-redis of `go.mod`, and what that README says go-redis does to a scripted server.

```sh
go -C benchmarks test -race -v -timeout 5m ./...
```

Run each benchmark once, to check that it runs:

```sh
go -C benchmarks test -run '^$' -bench . -benchtime=1x -timeout 5m .
```

Regenerate the in-memory tables, on a quiet machine, and take the median of each sub-benchmark:

```sh
go -C benchmarks test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms -timeout 30m . | tee mem.txt
benchstat mem.txt
```

Regenerate the loopback TCP table the same way, over real sockets to the mock:

```sh
MOCK_TCP=1 go -C benchmarks test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms -timeout 30m . | tee tcp.txt
benchstat tcp.txt
```

Run one scenario, or one client:

```sh
go -C benchmarks test -run '^$' -bench '^BenchmarkHMGetScan$' -benchmem -count=3 -benchtime=500ms -timeout 10m .
go -C benchmarks test -run '^$' -bench '/redisgo' -benchmem -count=3 -benchtime=500ms -timeout 10m .
```

Run against a live Redis, which the suite seeds with keys under `bench:`, overwriting them:

```sh
REDIS_ADDR=127.0.0.1:6379 go -C benchmarks test -run '^$' -bench . -benchmem -count=3 -benchtime=500ms -timeout 30m .
```

Run without the GC ballast, or with another size in MiB:

```sh
BENCH_BALLAST_MB=0 go -C benchmarks test -run '^$' -bench '^BenchmarkGetLarge16KB$' -benchmem -benchtime=500ms -timeout 10m .
```

## How to read the results

- A benchmark is a scenario, as `BenchmarkHMGetScan`, and a sub-benchmark is a client, as `/redisgo` or `/rueidis`.
- `ns/op` is the time of one call, `B/op` and `allocs/op` what it allocates, and `reads/op` and `writes/op` the calls of `Read` and `Write` on the `net.Conn` that it makes.
- The in-memory mock (the default) measures the client alone: it has no syscalls and replies at once.
- The loopback TCP mock (`MOCK_TCP=1`) adds the syscalls and the round trip of a socket, which dominate a serial command.
- A live server (`REDIS_ADDR`) adds the work of Redis, and keeps the default timeouts of each client.

## Clients

| Client | Module | Version | Protocol | Transport and pool |
| :--- | :--- | :--- | :--- | :--- |
| `redisgo` | `github.com/xiaost/redisgo` | local (`..`) | RESP2 | Pool of 64 (`WithMaxIdle`, `WithMaxActive`), read buffer of 2 KB, which grows for a larger reply and keeps up to 64 KB |
| `redigo` | `github.com/gomodule/redigo` | `v1.9.3` | RESP2 | Pool of 64 (`MaxIdle`, `MaxActive`), fixed 4 KB `bufio.Reader` |
| `go-redis` | `github.com/redis/go-redis/v9` | `v9.24.1` | RESP3 | Pool of 64 (`PoolSize`), fixed 32 KB `bufio.Reader` |
| `rueidis` | `github.com/redis/rueidis` | `v1.0.80` | RESP3 | Auto-pipelining over 4 shared connections, fixed 512 KB `bufio.Reader`, `DisableCache: true` |

## Method

- **In-memory mock.**
  [`mockConn`](mock.go) is a full-duplex `net.Conn` in memory that parses each command and copies its reply without allocating (`TestMockConnZeroAlloc`).
  Readers and writers in other goroutines, as those of `rueidis`, do not block each other.
- **Loopback TCP mock.**
  The same protocol over `127.0.0.1` sockets with `TCP_NODELAY`, with no Redis.
- **I/O counts.**
  Each connection counts its `Read` and `Write` calls on cache lines of their own, which costs no allocation, and the benchmark reports them per op.
- **GC ballast.**
  When `-bench` is set, `TestMain` keeps a 100 MiB slice without pointers (`BENCH_BALLAST_MB`), so that each client runs under the same GC target, as in a service with a heap.
  Without it, a client with large buffers of its own, as `rueidis`, raises its own GC target and is collected less often.
- **Same setup for each.**
  The pools hold 64 connections; the mock modes turn off the timeouts of each command; `go-redis` turns off maintenance notifications; `rueidis` runs with `DisableCache` and `ForceSingleClient`, its 4 connections dialed before the timer.
  Each sub-benchmark makes one call before `b.Loop`, and `ParallelGet` warms every goroutine before `b.ResetTimer`.

## Results

Measured at `c01d329` with `go1.26.12` on `darwin/arm64` (Apple M5 Max, `GOMAXPROCS=18`), median of 3 runs at `-benchtime=500ms`, with the 100 MiB ballast.
Bold marks the best of a column within a scenario where the rows differ.

### In memory: single keys

| Scenario | Client | ns/op | reads / writes per op | B/op | allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `Set` (`SET k v EX 60`) | `redisgo` | **161.2** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 231.3 | 1.00 / 1.00 | 88 | 2 |
| | `go-redis` | 473.6 | 1.00 / 1.00 | 242 | 4 |
| | `rueidis` | 253.6 | 1.00 / 1.00 | **0** | **0** |
| `GetString` (`GET` 100 B) | `redisgo` (`String`) | 133.3 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-append` (`AppendBytes`) | **122.8** | 1.00 / 1.00 | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | 130.6 | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 223.1 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 426.6 | 1.00 / 1.00 | 288 | 3 |
| | `rueidis` | 225.4 | 1.00 / 1.00 | 112 | 1 |
| `GetLarge16KB` (`GET` 16 KB) | `redisgo-bytes` (`Bytes`) | 939.9 | **1.00 / 1.00** | 16,384 | 1 |
| | `redisgo-append` (`AppendBytes`) | 401.8 | **1.00 / 1.00** | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | **266.9** | **1.00 / 1.00** | **0** | **0** |
| | `redigo` | 844.3 | 3.00 / 1.00 | 16,448 | 4 |
| | `go-redis` | 1,142 | **1.00 / 1.00** | 18,608 | 3 |
| | `rueidis` | 1,076 | **1.00 / 1.00** | 16,384 | 1 |
| `Incr` (`INCR` counter) | `redisgo` | **123.5** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 185.6 | 1.00 / 1.00 | 40 | 2 |
| | `go-redis` | 406.6 | 1.00 / 1.00 | 160 | 2 |
| | `rueidis` | 213.7 | 1.00 / 1.00 | **0** | **0** |

### In memory: several keys and hashes

| Scenario | Client | ns/op | reads / writes per op | B/op | allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `MGet5` (`MGET` 5 keys, 1 nil) | `redisgo` | **283.3** | 1.00 / 1.00 | **160** | **2** |
| | `redigo` | 384.5 | 1.00 / 1.00 | 256 | 11 |
| | `go-redis` | 666.2 | 1.00 / 1.00 | 528 | 16 |
| | `rueidis` | 385.5 | 1.00 / 1.00 | 240 | 5 |
| `HGetAll10` (`HGETALL` 10 fields) | `redisgo` | **667.9** | 1.00 / 1.00 | **904** | **5** |
| | `redigo` | 1,154 | 1.00 / 1.00 | 2,008 | 68 |
| | `go-redis` | 1,030 | 1.00 / 1.00 | 1,224 | 26 |
| | `rueidis` | 886.2 | 1.00 / 1.00 | 1,800 | 25 |
| `HMGetScan` (4 typed fields) | `redisgo` | **259.8** | 1.00 / 1.00 | **5** | **1** |
| | `redigo` | 469.7 | 1.00 / 1.00 | 352 | 18 |
| | `go-redis` | 804.9 | 1.00 / 1.00 | 520 | 17 |
| | `rueidis` | 401.7 | 1.00 / 1.00 | 176 | 5 |

### In memory: pipelines, transactions, and concurrency

| Scenario | Client | ns/op | reads / writes per op | B/op | allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `Pipeline10` (10 `SET`) | `redisgo` | **846.6** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 1,062 | 1.00 / 1.00 | 344 | 11 |
| | `go-redis` | 2,035 | 1.00 / 1.00 | 3,044 | 51 |
| | `rueidis` | 1,270 | 1.00 / 1.00 | 608 | 3 |
| `Tx` (`MULTI`, 2 `INCR`, `EXEC`) | `redisgo` | **360.3** | 2.00 / 2.00 | **0** | **0** |
| | `redigo` | 426.8 | **1.00 / 1.00** | 176 | 10 |
| | `go-redis` | 931.4 | **1.00 / 1.00** | 928 | 22 |
| | `rueidis` | 580.4 | **1.00 / 1.00** | 432 | 8 |
| `ParallelGet` (100 B, 18 goroutines) | `redisgo` (`String`) | 313.1 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-zerocopy` (`WithReply`) | **311.5** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 608.9 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 801.2 | 1.00 / 1.00 | 289 | 3 |
| | `rueidis` | 323.1 | **0.47 / 0.68** | 112 | 1 |

### Loopback TCP

The other serial single-command scenarios (`Set`, `GetString`, `Incr`, `MGet5`, `HMGetScan`) all sit near the loopback round trip of macOS, about 14.2 to 15.6 µs, and are left out.

| Scenario | Client | ns/op | reads / writes per op | B/op | allocs/op |
| :--- | :--- | ---: | :---: | ---: | ---: |
| `GetLarge16KB` (`GET` 16 KB) | `redisgo-bytes` (`Bytes`) | 15,993 | **1.00 / 1.00** | 16,384 | 1 |
| | `redisgo-append` (`AppendBytes`) | 14,588 | **1.00 / 1.00** | **0** | **0** |
| | `redisgo-zerocopy` (`WithReply`) | **14,306** | **1.00 / 1.00** | **0** | **0** |
| | `redigo` | 16,114 | 3.00 / 1.00 | 16,448 | 4 |
| | `go-redis` | 16,088 | **1.00 / 1.00** | 18,608 | 3 |
| | `rueidis` | 15,901 | **1.00 / 1.00** | 16,384 | 1 |
| `HGetAll10` (`HGETALL` 10 fields) | `redisgo` | **14,808** | 1.00 / 1.00 | **904** | **5** |
| | `redigo` | 15,916 | 1.00 / 1.00 | 2,008 | 68 |
| | `go-redis` | 15,930 | 1.00 / 1.00 | 1,224 | 26 |
| | `rueidis` | 15,308 | 1.00 / 1.00 | 1,800 | 25 |
| `Pipeline10` (10 `SET`) | `redisgo` | **14,377** | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 15,004 | 1.00 / 1.00 | 344 | 11 |
| | `go-redis` | 17,524 | 1.00 / 1.00 | 3,044 | 51 |
| | `rueidis` | 15,284 | 1.00 / 1.00 | 608 | 3 |
| `Tx` (`MULTI`, 2 `INCR`, `EXEC`) | `redisgo` | 29,471 | 2.00 / 2.00 | **0** | **0** |
| | `redigo` | **14,377** | **1.00 / 1.00** | 176 | 10 |
| | `go-redis` | 15,568 | **1.00 / 1.00** | 928 | 22 |
| | `rueidis` | 14,549 | **1.00 / 1.00** | 432 | 8 |
| `ParallelGet` (100 B, 18 goroutines) | `redisgo` (`String`) | 9,320 | 1.00 / 1.00 | 112 | 1 |
| | `redisgo-zerocopy` (`WithReply`) | 9,217 | 1.00 / 1.00 | **0** | **0** |
| | `redigo` | 9,372 | 1.00 / 1.00 | 288 | 5 |
| | `go-redis` | 9,405 | 1.00 / 1.00 | 288 | 3 |
| | `rueidis` | **3,646** | **0.32 / 0.81** | 112 | 1 |

## Where another client is ahead

One item per scenario, with its reason.

- `GetLarge16KB`, `redisgo-bytes` against `redigo` in memory and `rueidis` over loopback TCP:
  `redigo` reads a bulk string larger than its 4 KB buffer straight into the slice it returns, which saves the copy out of the read buffer that `Bytes` makes, at the cost of 3 reads per op.
  Over loopback TCP those reads cost more than the copy, putting `redigo` behind `redisgo-bytes`, while `rueidis` sits within 1% near the loopback round trip; `AppendBytes` reuses its buffer without allocating, and `WithReply` makes no copy at all, leading in both modes.
- `ParallelGet` over loopback TCP, every pooled client against `rueidis`:
  `rueidis` pipelines the concurrent calls of many goroutines on its shared connections, so that one write and one read serve several calls (0.32 reads per op; 0.47 in memory, where `redisgo` is still faster), where a pooled client waits one round trip per call on a connection of its own (all four pooled rows sit together around 9.2 to 9.4 µs).
  This client never batches the commands of different goroutines together, for a command would then wait for, and fail with, those of other callers (`AGENTS.md`, principle 4).
  It batches when asked, with `Pipeline`, which runs 10 commands in about one round trip (`Pipeline10`).
- `Tx` over loopback TCP (and in I/O calls per op in memory):
  `Tx` waits for the reply to `MULTI` before it writes the queued commands and `EXEC`, so that a server that refuses `MULTI` cannot run them outside the transaction.
  That is two round trips (2.00 reads and writes per op) where `redigo`, `go-redis`, and `rueidis` take one; in memory `redisgo` remains ahead in `ns/op`, and over loopback TCP the charter decides the extra round trip, principle 1 over principle 4.
