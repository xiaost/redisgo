// Package redisgo is a zero-dependency Redis client (RESP2) with safe defaults
// and allocation-free hot paths. It talks to a single Redis server: Cluster,
// Sentinel, and RESP3 are not supported.
//
// Create a [Client] with [Open] or [OpenURL] and share it across goroutines:
//
//	client, err := redisgo.Open("127.0.0.1:6379")
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//
//	if err := client.Exec(ctx, "SET", "key", "value", "EX", 60); err != nil {
//		return err
//	}
//	s, err := client.String(ctx, "GET", "key") // ErrNil if the key is missing
//
// Use [Client.Pipeline] to batch commands, [Client.Tx] and [Client.Watch] for
// transactions, [Client.Scan] with [Cmd] to unpack a reply into typed
// destinations, and [Client.Subscribe] for Pub/Sub. A [Conn] is a single
// connection with the same command methods, not safe for concurrent use.
//
// Each call of a Client may run on another connection. So a command that
// changes the state of its connection, such as SELECT, AUTH, MULTI, or WATCH,
// fails with [ErrSessionCommand] in a method that runs one command: use
// [WithDB] and the other options, Client.Tx, Client.Watch, or
// [Client.WithConn], which lends one connection.
//
// # Arguments
//
// Arguments may be string, []byte, bool ("1" or "0"), and int, uint, and
// float types of any size. []string, [][]byte, []bool, []int, []int32,
// []int64, []uint32, []uint64, []float32, []float64, []any, and map[string]T
// with T string, []byte, int, int64, float64, or any (holding scalars) are
// flattened into separate arguments, a map as each key before its value.
// A multi-entry map must start at a field or key in HSET, HMSET, MSET, or
// MSETNX, or cover aligned pairs within the count in HSETEX or MSETEX.
// For any other command or position, pass ordered arguments in a []any.
// A single-entry map has a defined order; ZADD rejects all maps.
// A float that represents a Redis integer is sent as that exact integer.
// Floating-point negative zero is sent as "-0" so its sign survives SET
// and GET; pass integer 0 to commands such as INCRBY that reject "-0".
// Other types fail with [ErrInvalidArgType], named types included: convert
// them. The error says which argument, and what to pass.
//
// That goes for the types that mean one thing in one command and another in
// the next, which only the caller can tell. Of a time.Duration, pass
// [Seconds] or [Milliseconds]; of a time.Time, its Unix time or its text; of
// a net.IP, its text or its bytes.
//
//	err := client.Exec(ctx, "EXPIRE", "key", redisgo.Seconds(ttl))
//
// So does what Redis would take for other than it says, where this package
// knows the command: see [Seconds] for a time, and ZADD takes no map, for
// its scores come before their members.
//
// # Replies
//
// A nil reply, as to a GET of a missing key or a SET with NX that did not
// set, is [ErrNil] except where the method reports nil another way:
// [Client.OK], [Optional] in [Client.Scan], and [Reply.IsNil] in
// [Client.WithReply]. A write can succeed with a nil reply: SET with GET
// returns the old value, which may be missing. [Client.Exec] and [Client.Run]
// accept nil replies from scripts and functions. A getter that does not
// take the type of the reply fails with [ErrTypeMismatch] after the command
// ran.
//
// [Client.Scan] and [Conn.Scan] reject unsupported destination types and
// typed nil pointers before sending the command or invoking the script.
// A shape mismatch or a value that does not parse is detected only after
// Redis replies. [Pipeline.RecvScan] reads a command already queued.
//
// # Convenience and allocations
//
// The getters return values the caller owns, which is the simple and safe
// default. Where a hot path must not allocate, there is a scoped alternative:
//
//   - [Client.Exec], [Client.OK], [Client.Int64], [Client.Float64], and
//     [Client.Bool] do not allocate.
//   - [Client.String] and [Client.Bytes] allocate the returned value.
//     [Client.AppendBytes] appends to the caller's buffer instead, and
//     [Client.WithReply] with [Reply.RawBytes] reads the reply in place; the
//     bytes are valid only inside the callback.
//   - [Client.Strings], [Client.BytesSlice], and [Client.StringMap] allocate
//     what they return; [Reply.Array] inside [Client.WithReply] reads the
//     elements in place.
//   - [Client.Scan] does not allocate for numeric and bool destinations, plain
//     or [Optional], and for reused *[]byte destinations.
//   - [Subscription.Receive] copies each message; [Conn.RecvReply] reads it in
//     place.
//
// The same applies to [Conn] and the Recv methods of [Pipeline]. A reply over
// 64KB, or over [WithReadBuffer] if larger, also allocates a temporary read
// buffer, except a bulk string read by String, Bytes, or AppendBytes.
//
// # Contexts and timeouts
//
// [WithReadTimeout] and [WithWriteTimeout] bound each reply and each write,
// and a context deadline bounds the whole call, the wait for a pooled
// connection included; whichever comes first applies. A blocking command such
// as BLPOP or XREAD BLOCK adds its own timeout to the read timeout, or
// removes the read timeout if it blocks forever, so it needs no setup.
//
// Canceling the context ends the wait for a connection, for the reply to a
// blocking command, and for a message in [Subscription.Receive] or
// [Conn.RecvReply]. [Client.Close] ends them too, but for a message in
// Conn.RecvReply and on a Conn of [Client.Dial]. Other I/O in progress runs
// to its timeout. Watching a context that can be canceled makes a blocking
// command allocate.
//
// If a timeout or cancellation interrupts a command after it was sent,
// Redis may still have run it. Losing the reply closes the [Conn]; later
// calls on it return an error matching [ErrClosed]. A context that ends
// while waiting for the pool has not sent a command.
package redisgo
