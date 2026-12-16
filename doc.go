// Package redisgo is a lean, high-performance RESP2 client for one Redis
// server with zero external dependencies. Cluster, Sentinel, and RESP3 are not
// supported.
//
// Open a [Client], share it across goroutines, and pass a [Command] from [Cmd],
// [Script.Cmd], or [Script.CmdSHA]:
//
//	client, err := redisgo.Open("127.0.0.1:6379")
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//
//	err = client.Exec(ctx, redisgo.Cmd("SET", "key", "value", "EX", redisgo.Seconds(time.Minute)))
//	s, err := client.String(ctx, redisgo.Cmd("GET", "key")) // ErrNil if missing
//
// # Commands and Scope
//
// redisgo focuses on the RESP2 protocol and connection lifecycle: it does not
// check Redis business command syntax, option names, or command-specific unit
// rules, so any server or module command is sent as written. Every command is
// sent once and never retried.
//
// Only protocol-control commands are refused with [ErrInvalidArgument]:
//   - dedicated APIs: MULTI, EXEC, DISCARD ([Client.Tx]), WATCH, UNWATCH
//     ([Client.Watch]), SUBSCRIBE, PSUBSCRIBE, UNSUBSCRIBE, PUNSUBSCRIBE
//     ([Client.Subscribe], [Subscription]), and MONITOR ([Client.Monitor]);
//   - unsupported protocol modes: HELLO with protocol != 2, SSUBSCRIBE,
//     SUNSUBSCRIBE, SYNC, PSYNC, REPLCONF, and CLIENT REPLY OFF or SKIP;
//   - on single-command [Client] methods: connection-state commands (SELECT,
//     AUTH, HELLO with AUTH or SETNAME, RESET, QUIT, ASKING, READONLY,
//     READWRITE, CLIENT SETNAME/SETINFO/CACHING/NO-EVICT/NO-TOUCH/TRACKING/KILL,
//     SCRIPT DEBUG) and connection-dependent commands (WAIT, WAITAOF).
//
// # API Overview
//
//   - Single value: [Client.Exec] (discard reply), [Client.OK], [Client.String],
//     [Client.Bytes], [Client.Int], [Client.Int64], [Client.Float64],
//     [Client.Bool], [Client.Strings], [Client.BytesSlice], [Client.StringMap].
//   - Multiple or nullable values: [Client.Scan] with [Optional].
//   - Zero-allocation reads: [Client.AppendBytes] into a reused buffer, or
//     [Client.WithReply] with [Reply.RawBytes] / [Reply.Array] (valid only in fn).
//   - Batching & transactions: [Client.Pipeline], [Client.Tx], [Client.Watch].
//   - Streams & iterators: [Client.ScanKeys], [Client.SScan], [Client.HScan],
//     [Client.ZScan], [Client.ScanPage], [Client.Subscribe], [Client.PSubscribe],
//     [Client.Monitor].
//   - Dedicated connection: [Client.WithConn] (pooled), [Client.Dial], [Dial],
//     [DialURL], [NewConn].
//   - Testing without Redis: subpackage [github.com/xiaost/redisgo/redistest]
//     provides an in-memory RESP2 mock server via [WithNetDialer] with zero
//     production overhead.
//
// [Conn] mirrors [Client] on all command, script, batch, transaction, and scan
// methods; WithConn, Subscribe, PSubscribe, and Monitor are Client-only.
//
// # Arguments and Formatting Wrappers
//
// Accepted argument types are a closed set: string, []byte, bool ("1"/"0"),
// all signed/unsigned integer types, float32, float64, [Seconds], [Milliseconds],
// and flattened slices ([]string, [][]byte, []bool, []int, []int32, []int64,
// []uint32, []uint64, []float32, []float64, []any up to depth 8).
//
// Ambiguous or unordered types fail with [ErrInvalidArgument] before I/O:
//   - time.Duration: pass [Seconds](d), [Milliseconds](d), or d.Seconds();
//   - time.Time: pass t.Unix(), t.UnixMilli(), or t.Format(time.RFC3339Nano);
//   - net.IP: pass ip.String() or []byte(ip);
//   - maps, other slices, structs, and other named types: flatten or convert.
//
// Whole-number floats encode as exact integers; -0.0 encodes as "-0".
//
// # Allocations
//
// Under a cancelable ctx with deadline, for an inline non-blocking [Cmd] and a
// reply up to 64KB (<= 1024 top-level / <= 4096 nested array elements):
//   - 0 allocs/op: Exec, OK, Int, Int64, Float64, Bool, AppendBytes (with cap),
//     WithReply + RawBytes, Scan / Pipeline.RecvScan into numeric/bool
//     (plain or Optional) or reused *[]byte, pooled Pipeline/Tx/WithConn,
//     Subscription.ReceiveReply, and RedisError.Code;
//   - 1 alloc/op: String, Bytes (returned value only), and Subscription.Receive
//     on a named channel (payload only).
//
// Stored/interface-passed Commands, [Command.Blocking] watches, and switching
// ctx on a [Subscription] allocate as expected.
//
// # Timeouts, Blocking Commands, and Cancellation
//
// Ordinary calls check ctx.Err() before I/O and bound each read/write by
// min(ctx.Deadline(), timeout) (30s defaults, 0 allocs); canceling ctx does
// not interrupt an in-flight non-blocking read or write.
//
// Mark blocking commands (such as BLPOP, XREAD BLOCK, or WAIT on a [Conn])
// with [Command.Blocking]: it skips [WithReadTimeout] until the first reply
// byte arrives, watches ctx.Done() and [Client.Close] for immediate
// interruption, re-arms WithReadTimeout for the rest of the frame, and refuses
// a ctx that cannot end. The default TCP dialer enables Keepalive (15s idle,
// 5s interval, 3 probes) to detect dead peers on idle connections.
//
// Timeouts caused by ctx's deadline match context.DeadlineExceeded once
// ctx.Err() reports it; option timeouts match os.ErrDeadlineExceeded.
package redisgo
