// Package redisgo is a zero-dependency Redis client (RESP2) with safe defaults
// and allocation-free hot paths.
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
// transactions, and [Client.Scan] with [Cmd] to unpack a reply into typed
// destinations. A [Conn] is a single connection with the same command methods,
// not safe for concurrent use.
//
// # Arguments
//
// Arguments may be string, []byte, bool, int, uint, and float types of any
// size, and time.Time. []string, [][]byte, []bool, []int, []int32, []int64,
// []uint32, []uint64, []float32, []float64, []any, and map[string]T with T
// string, []byte, int, int64, float64, or any (holding scalars) are flattened
// into separate arguments. Other types fail with [ErrInvalidArgType].
//
// # Allocations
//
// Getters return values the caller owns. Typical allocations per call:
//
//   - [Client.Exec], [Client.OK], [Client.Int64], [Client.Float64], and
//     [Client.Bool] do not allocate.
//   - [Client.String] and [Client.Bytes] allocate only the returned value.
//   - [Client.AppendBytes] does not allocate when the caller's buffer has room.
//   - [Client.WithReply] with [Reply.RawBytes] reads the reply in place; the
//     bytes are valid only inside the callback.
//   - [Client.Scan] does not allocate for numeric and bool destinations, plain
//     or [Optional], and for reused *[]byte destinations.
//   - [Client.Strings], [Client.BytesSlice], and [Client.StringMap] allocate
//     what they return; [Reply.Array] inside [Client.WithReply] reads the
//     elements in place.
//
// The same applies to [Conn] and the Recv methods of [Pipeline]. A reply over
// 64KB, or over [WithReadBuffer] if larger, also allocates a temporary read
// buffer, except a bulk string read by String, Bytes, or AppendBytes.
//
// # Contexts and timeouts
//
// A context deadline bounds the wait for a pooled connection and every read
// and write of the call, together with [WithReadTimeout] and
// [WithWriteTimeout]. Canceling the context ends that wait but does not
// interrupt I/O in progress, except a blocked read in [Conn.RecvReply].
package redisgo
