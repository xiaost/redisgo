package redisgo

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFixedPairMapPosition(t *testing.T) {
	multi := map[string]string{"A": "b", "B": "c"}
	one := map[string]int{"f": 1}
	for _, cmd := range []string{"HSET", "hmset", "MSET", "msetnx"} {
		hash := isAny(cmd, "HSET", "HMSET")
		for _, tc := range []struct {
			name string
			args []any
			fail bool
		}{
			{"aligned", []any{multi}, false},
			{"nested aligned", []any{[]any{[]string{"k1", "v1"}, []any{one, multi}}}, false},
			{"misaligned", []any{"k1", multi, "v3"}, true},
			{"both parities", []any{multi, []any{[]int{1}, []any{one, multi}}, "v5"}, true},
			{"single straddles pairs", []any{"k1", one, "v2", multi}, false},
			{"empty at value", []any{"k1", map[string]int{}, "v1", multi}, false},
		} {
			t.Run(cmd+"/"+tc.name, func(t *testing.T) {
				args := tc.args
				if hash {
					args = []any{[]any{"hash", args}}
				}
				checkPairSend(t, cmd, args, tc.fail)
			})
		}
		if hash {
			checkPairSend(t, cmd, []any{multi, "v"}, true)
			checkPairSend(t, cmd, []any{one, "v", multi}, false)
		}
	}
}

func checkPairSend(t *testing.T, cmd string, args []any, fail bool) {
	t.Helper()
	conn := newTestConn("", 0)
	err := conn.Send(t.Context(), cmd, args...)
	if fail {
		if !errors.Is(err, ErrInvalidArgType) || conn.Pending() != 0 || conn.bw.Buffered() != 0 {
			t.Fatalf("%s: error %v, pending %d, buffered %d", cmd, err, conn.Pending(), conn.bw.Buffered())
		}
	} else if err != nil || conn.Pending() != 1 {
		t.Fatalf("%s: error %v, pending %d", cmd, err, conn.Pending())
	}
}

func TestMultiMapOutsidePairCommands(t *testing.T) {
	pairs := map[string]int{"A": 0, "B": 0}
	prefix := []any{"stream", "group", "consumer", 0, "1-0", "FORCE"}
	for pos := 0; pos <= len(prefix); pos++ {
		t.Run("XCLAIM/"+strconv.Itoa(pos), func(t *testing.T) {
			checkPairSend(t, "XCLAIM", []any{prefix[:pos], []any{pairs}, "1-0", "FORCE", "JUSTID"}, true)
		})
	}
	for _, cmd := range []string{"MGET", "HGETEX", "HSETNX", "EVAL", "EVALSHA", "custom.command"} {
		t.Run(cmd, func(t *testing.T) {
			checkPairSend(t, cmd, []any{"k", []any{pairs}}, true)
		})
	}
	checkPairSend(t, "XREAD", []any{"STREAMS", pairs}, true)
}

func TestRedisMapWriteOrder(t *testing.T) {
	ctx := t.Context()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()
	prefix := "redisgo:ci:map-order:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	for _, cmd := range []string{"HSET", "HMSET", "MSET", "MSETNX"} {
		t.Run(cmd, func(t *testing.T) {
			key := prefix + cmd
			first, second := key+"1", key+"2"
			left, right := key+"a", key+"b"
			defer conn.Exec(ctx, "DEL", key, first, second, left, right)
			pairs := map[string]string{first: left, second: right}
			bad, good := []any{key, pairs, key}, []any{pairs}
			read := Cmd("MGET", first, second)
			if isAny(cmd, "HSET", "HMSET") {
				bad, good = []any{key, bad}, []any{key, good}
				read = Cmd("HMGET", key, first, second)
			}
			if err := conn.Exec(ctx, cmd, bad...); !errors.Is(err, ErrInvalidArgType) {
				t.Fatalf("misaligned map: %v", err)
			}
			if count, err := conn.Int64(ctx, "EXISTS", key, first, second, left, right); err != nil || count != 0 {
				t.Fatalf("refused write: %d keys, error %v", count, err)
			}
			if err := conn.Exec(ctx, cmd, good...); err != nil {
				t.Fatal(err)
			}
			var values []string
			if err := conn.Scan(ctx, read, &values); err != nil || len(values) != 2 || values[0] != left || values[1] != right {
				t.Fatalf("aligned map: %v, error %v", values, err)
			}
		})
	}
	t.Run("XCLAIM", func(t *testing.T) {
		defer conn.Exec(ctx, "DEL", prefix)
		id, err := conn.String(ctx, "XADD", prefix, "*", "f", "v")
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Exec(ctx, "XGROUP", "CREATE", prefix, "g", "0"); err != nil {
			t.Fatal(err)
		}
		claim := func(options any) error {
			return conn.Exec(ctx, "XCLAIM", prefix, "g", "c", 0, id, "FORCE", options)
		}
		if err := claim(map[string]int{"IDLE": 90000, "TIME": 1}); !errors.Is(err, ErrInvalidArgType) {
			t.Fatalf("unordered claim: %v", err)
		}
		for _, lastIdle := range []bool{true, false} {
			options := []any{"IDLE", 90000, "TIME", 1}
			if lastIdle {
				options = []any{"TIME", 1, "IDLE", 90000}
			}
			if err := claim(options); err != nil {
				t.Fatal(err)
			}
			idle, err := conn.Int64(ctx, "EVAL", "return redis.call('XPENDING',KEYS[1],'g','-','+',1)[1][3]", 1, prefix)
			if err != nil || idle < 90000 || (idle < time.Hour.Milliseconds()) != lastIdle {
				t.Fatalf("claim %v: idle %dms, error %v", options, idle, err)
			}
		}
	})
}

func TestCommandExpiryUnits(t *testing.T) {
	seconds, millis := Seconds(2*time.Second), Milliseconds(2*time.Second)
	const (
		wantSeconds = " takes seconds: pass Seconds(d)"
		wantMillis  = " takes milliseconds: pass Milliseconds(d)"
		wantUnix    = " takes a Unix time, not a duration: pass t.Unix()"
		wantUnixMs  = " takes a Unix time, not a duration: pass t.UnixMilli()"
		ordered     = " cannot use a multi-entry map here: pass ordered arguments in a []any"
	)
	for _, tc := range []struct {
		name, cmd string
		args      []any
		want      string
	}{
		{"map before EX", "SET", []any{"k", "v", map[string]string{"IFEQ": "PX"}, "EX", millis}, "SET EX" + wantSeconds},
		{"map before PX", "SET", []any{"k", "v", []any{map[string][]byte{"IFNE": []byte("EX")}, []byte("px")}, seconds}, "SET PX" + wantMillis},
		{"map before EXAT", "SET", []any{"k", "v", map[string]any{"IFNE": 1}, "EXAT", seconds}, "SET EXAT" + wantUnix},
		{"map before PXAT", "SET", []any{"k", "v", map[string]int{"IFEQ": 1}, "PXAT", millis}, "SET PXAT" + wantUnixMs},
		{"map value is comparison data", "SET", []any{"k", "v", map[string]string{"IFEQ": "EX"}, "PX", millis}, ""},
		{"map value is an option", "SET", []any{"k", "v", map[string]string{"NX": "EX"}, millis}, "SET EX" + wantSeconds},
		{"map ends with comparison option", "SET", []any{"k", "v", map[string]string{"GET": "IFEQ"}, millis, "EX", seconds}, ""},
		{"ordered pairs after key and value", "SET", []any{map[string]string{"k": "v"}, "EX", millis}, "SET EX" + wantSeconds},
		{"map supplies key and comparison", "SET", []any{map[string]string{"IFEQ": "PX", "IFNE": "EX"}, "EX", millis}, "SET" + ordered},
		{"map order chooses SET value", "SET", []any{"k", map[string]string{"v": "GET", "IFEQ": "IFEQ"}, "PX", millis}, "SET" + ordered},
		{"map order chooses value without duration", "SET", []any{"k", map[string]string{"v": "GET", "IFEQ": "IFEQ"}, "PX", 60}, "SET" + ordered},
		{"identical repeated expiry", "SET", []any{"k", "v", map[string]int{"PX": 1000, "px": 1000}}, "SET" + ordered},
		{"ordered repeated expiry", "SET", []any{"k", "v", "PX", 90000, "px", 60000}, ""},
		{"unordered delivery time", "xclaim", []any{"s", "g", "c", 0, "1-0", []any{map[string]int{"idle": 1, "TIME": 1}}}, "XCLAIM" + ordered},
		{"ordered delivery time", "XCLAIM", []any{"s", "g", "c", 0, "1-0", []any{"TIME", 1, "IDLE", millis}}, ""},
		{"ordered single entry options", "XCLAIM", []any{"s", "g", "c", 0, "1-0", map[string]int{"IDLE": 1}, map[string]int{"TIME": 1}}, ""},
		{"binary expiry keyword", "SET", []any{"k", "v", []byte("PX\x00tail"), seconds}, "SET PX" + wantMillis},
		{"binary comparison keyword", "SET", []any{"k", "v", "IFEQ\x00tail", "EX", "PX", seconds}, "SET PX" + wantMillis},
		{"binary comparison value", "SET", []any{"k", "v", "IFEQ", "PX\x00tail", "EX", seconds}, ""},
		{"pending options without duration", "XPENDING", []any{"s", "g", map[string]string{"IDLE": "100", "-": "+"}, 1}, "XPENDING" + ordered},
		{"absolute restore flag in map", "RESTORE", []any{"k", millis, "dump", map[string]string{"REPLACE": "ABSTTL"}}, "RESTORE ttl with ABSTTL" + wantUnixMs},
		{"absolute restore flag after map", "RESTORE", []any{"k", millis, "dump", map[string]int{"FREQ": 3}, "ABSTTL"}, "RESTORE ttl with ABSTTL" + wantUnixMs},
		{"restore idle after map", "RESTORE", []any{"k", 0, "dump", map[string]int{"FREQ": 3}, "IDLETIME", millis}, "RESTORE IDLETIME" + wantSeconds},
		{"restore persistent requires number", "RESTORE", []any{"k", Milliseconds(0), "dump"}, "RESTORE ttl of 0 means no expiry: pass the number 0 to say so"},
		{"restore persistent", "RESTORE", []any{"k", 0, "dump"}, ""},
		{"cluster restore unit", "RESTORE-ASKING", []any{"k", seconds, "dump"}, "RESTORE-ASKING ttl" + wantMillis},
		{"cluster restore absolute", "RESTORE-ASKING", []any{"k", millis, "dump", "ABSTTL"}, "RESTORE-ASKING ttl with ABSTTL" + wantUnixMs},
		{"counted field pairs in map", "HSETEX", []any{"h", map[string]int{"FIELDS": 2}, map[string]string{"PX": "EX", "EXAT": "PXAT"}, "PX", seconds}, "HSETEX PX" + wantMillis},
		{"field count in map", "HGETEX", []any{"h", map[string]int{"FIELDS": 2}, []string{"EX", "PX"}, "EX", millis}, "HGETEX EX" + wantSeconds},
		{"field data in map", "HSETEX", []any{"h", "FIELDS", 1, map[string]string{"EX": "PX"}, "PX", millis}, ""},
		{"map supplies numkeys and key", "MSETEX", []any{map[string]string{"1": "key"}, "value", "PX", seconds}, "MSETEX PX" + wantMillis},
		{"map supplies unordered numkeys", "MSETEX", []any{map[string]string{"1": "key", "2": "value"}, "value", "PX", seconds}, "MSETEX" + ordered},
		{"map supplies only key value pairs", "MSETEX", []any{2, map[string]string{"k": "PX", "v": "EX"}, "EX", seconds}, ""},
		{"map order chooses key without duration", "MSETEX", []any{1, map[string]int{"EX": 60, "PX": 1000}}, "MSETEX" + ordered},
		{"map order chooses field without duration", "HSETEX", []any{"h", "FIELDS", 1, map[string]int{"EX": 60, "PX": 1000}}, "HSETEX" + ordered},
		{"map starts at value", "MSETEX", []any{3, "a", []any{map[string]string{"A": "b", "B": "c"}}, "C"}, "MSETEX" + ordered},
		{"map starts at field value", "HSETEX", []any{"h", "FIELDS", 3, "a", map[string]string{"A": "b", "B": "c"}, "C"}, "HSETEX" + ordered},
		{"map after invalid count", "MSETEX", []any{"bad", map[string]int{"a": 1, "b": 2}}, "MSETEX" + ordered},
		{"map after counted data", "HSETEX", []any{"h", "FIELDS", 1, "f", "v", map[string]int{"a": 1, "b": 2}}, "HSETEX" + ordered},
		{"aligned after first field pair", "HSETEX", []any{"h", "FIELDS", 3, "a", "A", map[string]int{"b": 2, "c": 3}}, ""},
		{"single entry has defined order", "MSETEX", []any{2, "a", map[string]string{"A": "b"}, "B"}, ""},
		{"set member seconds", "saddex", []any{"s", "MNX", "EX", millis, "MEMBERS", 1, "m"}, "SADDEX EX" + wantSeconds},
		{"set member millis", "SADDEX", []any{"s", "PX", seconds, "MEMBERS", 1, "m"}, "SADDEX PX" + wantMillis},
		{"set member unix", "SADDEX", []any{"s", "EXAT", seconds, "MEMBERS", 1, "m"}, "SADDEX EXAT" + wantUnix},
		{"set member unix millis", "SADDEX", []any{"s", "PXAT", millis, "MEMBERS", 1, "m"}, "SADDEX PXAT" + wantUnixMs},
		{"members are data", "SADDEX", []any{"EX", "EX", seconds, "MEMBERS", 3, []any{"PXAT", millis, "EX"}}, ""},
		{"member relative seconds", "SEXPIRE", []any{"s", millis, "NX", "MEMBERS", 1, "m"}, "SEXPIRE" + wantSeconds},
		{"member fractional seconds", "SEXPIRE", []any{"s", Seconds(1500 * time.Millisecond), "MEMBERS", 1, "m"}, "SEXPIRE takes whole seconds, which 1.5s is not: use SPEXPIRE with Milliseconds(d), or round d"},
		{"member relative millis", "SPEXPIRE", []any{"s", seconds, "MEMBERS", 1, "m"}, "SPEXPIRE" + wantMillis},
		{"member absolute seconds", "SEXPIREAT", []any{"s", seconds, "MEMBERS", 1, "m"}, "SEXPIREAT" + wantUnix},
		{"member absolute millis", "SPEXPIREAT", []any{"s", millis, "MEMBERS", 1, "m"}, "SPEXPIREAT" + wantUnixMs},
		{"increment expiry", "increx", []any{"k", "BYINT", 3, "ex", millis, "ENX"}, "INCREX EX" + wantSeconds},
		{"increment fractional expiry", "INCREX", []any{"k", "EX", Seconds(1500 * time.Millisecond)}, "INCREX EX takes whole seconds, which 1.5s is not: use PX with Milliseconds(d), or round d"},
		{"increment millisecond expiry", "INCREX", []any{"k", "ENX", []any{[]byte("pX"), seconds}, "BYFLOAT", 0.5}, "INCREX PX" + wantMillis},
		{"increment absolute seconds", "INCREX", []any{"k", "LBOUND", 0, "EXAT", millis}, "INCREX EXAT" + wantUnix},
		{"increment absolute milliseconds", "INCREX", []any{"k", "PXAT", seconds, "UBOUND", 10, "SATURATE"}, "INCREX PXAT" + wantUnixMs},
		{"increment data and seconds", "INCREX", []any{"PX", "BYINT", millis, "UBOUND", 9999, "SATURATE", "EX", seconds}, ""},
		{"increment milliseconds", "INCREX", []any{"EX", "PX", millis, "ENX"}, ""},
		{"increment persist", "INCREX", []any{"k", "BYFLOAT", seconds, "PERSIST"}, ""},
		{"increment absolute numbers", "INCREX", []any{"k", "BYINT", seconds, "EXAT", 1900000000}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newTestConn("", 0)
			err := conn.Send(t.Context(), tc.cmd, tc.args...)
			if tc.want == "" {
				if err != nil || conn.Pending() != 1 {
					t.Fatalf("Send: %v, pending %d", err, conn.Pending())
				}
			} else if !errors.Is(err, ErrInvalidArgType) || err.Error() != "redisgo: invalid argument: "+tc.want {
				t.Fatalf("Send: got %v, want %s", err, tc.want)
			} else if conn.Pending() != 0 || conn.bw.Buffered() != 0 {
				t.Fatal("refused command was queued")
			}
		})
	}
}

func TestRedisIncrExUnits(t *testing.T) {
	ctx := t.Context()
	conn, err := Dial(ctx, "127.0.0.1:6379")
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()
	key := "redisgo:ci:increx:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	const ttl = 2 * time.Minute
	err = conn.Exec(ctx, "INCREX", key, "BYINT", 3, "LBOUND", 0, "UBOUND", 10, "SATURATE", "EX", Seconds(ttl), "ENX")
	var serverErr RedisError
	if errors.As(err, &serverErr) && strings.Contains(string(serverErr), "unknown command") {
		t.Skip("INCREX requires Redis 8.8")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(ctx, "DEL", key)
	if err := conn.Exec(ctx, "INCREX", key, "BYINT", 2, "PX", Seconds(ttl)); !errors.Is(err, ErrInvalidArgType) {
		t.Fatalf("INCREX PX with seconds: %v", err)
	}
	if got, err := conn.Int64(ctx, "GET", key); err != nil || got != 3 {
		t.Fatalf("refused increment changed value: %d, %v", got, err)
	}
	if got, err := conn.Int64(ctx, "PTTL", key); err != nil || got <= ttl.Milliseconds()/2 || got > ttl.Milliseconds() {
		t.Fatalf("INCREX EX: PTTL %d, %v", got, err)
	}
}

func TestRedisMemberExpiryAndBlockingMoves(t *testing.T) {
	ctx := t.Context()
	const addr = "127.0.0.1:6379"
	conn, err := Dial(ctx, addr)
	if err != nil {
		t.Skip("redis not available:", err)
	}
	defer conn.Close()
	prefix := "redisgo:ci:member-move:" + strconv.FormatInt(time.Now().UnixNano(), 10) + ":"
	requireCommands := func(t *testing.T, names ...string) {
		t.Helper()
		var missing string
		err := conn.WithReply(ctx, Cmd("COMMAND", "INFO", names), func(reply *Reply) error {
			info, err := reply.Array()
			if err != nil || len(info) != len(names) {
				t.Fatalf("COMMAND INFO %v: length %d, error %v", names, len(info), err)
			}
			for index := range info {
				if info[index].IsNil() {
					missing = names[index]
					break
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if missing != "" {
			t.Skip("server has no", missing)
		}
	}
	t.Run("set members", func(t *testing.T) {
		requireCommands(t, "SADDEX", "SEXPIRE", "SPEXPIRE", "SEXPIREAT", "SPEXPIREAT", "SPTTL", "SPERSIST")
		key := prefix + "set"
		defer conn.Exec(ctx, "DEL", key)
		const ttl = time.Minute
		for _, cmd := range []Command{
			Cmd("SADDEX", key, "EX", Seconds(ttl), "MEMBERS", 1, "EX"),
			Cmd("SEXPIRE", key, Seconds(ttl), "MEMBERS", 1, "EX"),
			Cmd("SPEXPIRE", key, Milliseconds(ttl), "MEMBERS", 1, "EX"),
			Cmd("SEXPIREAT", key, time.Now().Add(ttl).Unix(), "MEMBERS", 1, "EX"),
			Cmd("SPEXPIREAT", key, time.Now().Add(ttl).UnixMilli(), "MEMBERS", 1, "EX"),
		} {
			if err := conn.Run(ctx, cmd); err != nil {
				t.Fatalf("%s: %v", cmd.name, err)
			}
			var left []int64
			if err := conn.Scan(ctx, Cmd("SPTTL", key, "MEMBERS", 1, "EX"), &left); err != nil || len(left) != 1 ||
				left[0] < ttl.Milliseconds()/2 || left[0] > ttl.Milliseconds() {
				t.Fatalf("%s: member TTL %v ms, error %v", cmd.name, left, err)
			}
			if err := conn.Exec(ctx, "SPERSIST", key, "MEMBERS", 1, "EX"); err != nil {
				t.Fatal(err)
			}
		}
		if err := conn.Exec(ctx, "SADDEX", key, "EX", Milliseconds(ttl), "MEMBERS", 1, "other"); !errors.Is(err, ErrInvalidArgType) {
			t.Fatalf("SADDEX wrong unit: %v", err)
		}
		if exists, err := conn.Bool(ctx, "SISMEMBER", key, "other"); err != nil || exists {
			t.Fatalf("refused SADDEX added member: %v, %v", exists, err)
		}
	})
	for _, cmd := range []Command{
		Cmd("BLMOVEM", prefix+"list", prefix+"dst", "LEFT", "RIGHT", Seconds(150*time.Millisecond), "COUNT", 2, "BULK"),
		Cmd("BZMOVE", prefix+"zset", prefix+"dst", "MIN", Seconds(150*time.Millisecond), "COUNT", 2),
	} {
		t.Run(cmd.name, func(t *testing.T) {
			requireCommands(t, cmd.name)
			worker, err := Dial(ctx, addr, WithReadTimeout(50*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			defer worker.Close()
			if err := worker.Run(ctx, cmd); !errors.Is(err, ErrNil) {
				t.Fatalf("expected Redis timeout, got %v", err)
			}
			if err := worker.Exec(ctx, "PING"); err != nil {
				t.Fatalf("connection after timeout: %v", err)
			}
		})
	}
}

func TestXReadMapBlock(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		args      []any
		block     time.Duration
		want      string
	}{
		{"wrong unit after count", "XREAD", []any{map[string]int{"COUNT": 1}, "BLOCK", Seconds(time.Second), "STREAMS", "s", "$"}, 0, "XREAD BLOCK takes milliseconds: pass Milliseconds(d)"},
		{"numeric block after count", "XREAD", []any{map[string]int{"COUNT": 1}, "BLOCK", 250, "STREAMS", "s", "$"}, blockSlack + 250*time.Millisecond, ""},
		{"numeric block in map", "XREAD", []any{map[string]int{"BLOCK": 250}, "STREAMS", "s", "$"}, blockSlack + 250*time.Millisecond, ""},
		{"independent options in map", "XREAD", []any{map[string]int{"COUNT": 1, "BLOCK": 250}, "STREAMS", "s", "$"}, 0, "XREAD cannot use a multi-entry map here: pass ordered arguments in a []any"},
		{"group then numeric block", "XREADGROUP", []any{"GROUP", map[string]string{"BLOCK": "STREAMS"}, map[string]int{"COUNT": 1}, "BLOCK", 0, "STREAMS", "s", ">"}, -1, ""},
		{"group then wrong claim", "XREADGROUP", []any{map[string]string{"GROUP": "g"}, "c", map[string]int{"COUNT": 1}, "CLAIM", Seconds(time.Second), "STREAMS", "s", ">"}, 0, "XREADGROUP CLAIM takes milliseconds: pass Milliseconds(d)"},
		{"stream named BLOCK", "XREAD", []any{map[string]string{"STREAMS": "BLOCK"}, Seconds(time.Second)}, 0, ""},
		{"binary block keyword", "XREAD", []any{"BLOCK\x00tail", 250, "STREAMS", "s", "$"}, blockSlack + 250*time.Millisecond, ""},
		{"binary streams keyword", "XREAD", []any{"STREAMS\x00tail", "one", "BLOCK", "0", "0"}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newTestConn("", 0)
			err := conn.Send(t.Context(), tc.cmd, tc.args...)
			if tc.want == "" {
				if err != nil || conn.br.block != tc.block || conn.blocked != (tc.block != 0) {
					t.Fatalf("Send: %v, block %v, blocked %v; want %v", err, conn.br.block, conn.blocked, tc.block)
				}
			} else if !errors.Is(err, ErrInvalidArgType) || err.Error() != "redisgo: invalid argument: "+tc.want || conn.Pending() != 0 || conn.blocked {
				t.Fatalf("Send: %v, pending %d, blocked %v; want %s", err, conn.Pending(), conn.blocked, tc.want)
			}
		})
	}
}

func TestPositionalBlockMap(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []any
		wait time.Duration
		fail bool
	}{
		{"BLPOP", []any{[]any{map[string]int{"q": 0}}}, -1, false},
		{"BRPOP", []any{"q", map[string]float64{"other": 1.5}}, blockSlack + 1500*time.Millisecond, false},
		{"BLMPOP", []any{map[string]any{"2": true}, "q", "LEFT"}, blockSlack + 2*time.Second, false},
		{"BLPOP", []any{map[string]int{"q": 1, "other": 0}}, 0, true},
		{"BLPOP", []any{map[string]string{"a": "b", "c": "d"}, 2}, 0, true},
		{"blmovem", []any{"src", "dst", "LEFT", "RIGHT", Seconds(1500 * time.Millisecond), "EXACTLY", 2, "OBO"}, blockSlack + 1500*time.Millisecond, false},
		{"BLMOVEM", []any{"src", "dst", "LEFT", "RIGHT", Milliseconds(time.Second), "COUNT", 2, "BULK"}, 0, true},
		{"BZMOVE", []any{"src", "dst", "MIN", 0, "COUNT", 2}, -1, false},
		{"bzmove", []any{"src", "dst", "MAX", Seconds(0)}, 0, true},
		{"BZMOVE", []any{"src", "dst", "MIN", Milliseconds(time.Second)}, 0, true},
	} {
		conn := newTestConn("", 0)
		err := conn.Send(t.Context(), tc.cmd, tc.args...)
		if tc.fail {
			if !errors.Is(err, ErrInvalidArgType) || conn.Pending() != 0 || conn.bw.Buffered() != 0 {
				t.Errorf("%s %v: expected rejection before send, got %v", tc.cmd, tc.args, err)
			}
		} else if err != nil || conn.br.block != tc.wait {
			t.Errorf("%s %v: block %v, err %v; want %v", tc.cmd, tc.args, conn.br.block, err, tc.wait)
		}
	}
}

func TestXClaimUnitsAfterIDs(t *testing.T) {
	ids := make([]any, 512)
	for index := range ids {
		ids[index] = strconv.Itoa(index+1) + "-0"
	}
	args := []any{"s", "g", "c", Milliseconds(0), []any{ids, []string{"513-0", "514-0", "RETRYCOUNT"}}, 3, "JUSTID"}
	for _, tc := range []struct {
		option string
		value  any
		want   string
	}{
		{"IDLE", Seconds(time.Second), "XCLAIM IDLE takes milliseconds: pass Milliseconds(d)"},
		{"TIME", Milliseconds(time.Second), "XCLAIM TIME takes a Unix time, not a duration: pass t.UnixMilli()"},
		{"IDLE", Milliseconds(time.Second), ""},
	} {
		conn := newTestConn("", 0)
		err := conn.Send(t.Context(), "XCLAIM", append(args, tc.option, tc.value)...)
		if tc.want == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, ErrInvalidArgType) || err.Error() != "redisgo: invalid argument: "+tc.want || conn.Pending() != 0 {
			t.Fatalf("%s: got %v, pending %d; want %s", tc.option, err, conn.Pending(), tc.want)
		}
	}
}

func BenchmarkXClaimUnits(b *testing.B) {
	benchmarkXClaim(b, false)
}

func BenchmarkXClaimEncode(b *testing.B) {
	benchmarkXClaim(b, true)
}

func benchmarkXClaim(b *testing.B, encode bool) {
	for _, count := range []int{1, 16, 256, 1024, 4096} {
		ids := make([]any, count)
		for index := range ids {
			ids[index] = strconv.Itoa(index+1) + "-0"
		}
		for _, layout := range []string{"flat", "nested"} {
			b.Run(layout+"/"+strconv.Itoa(count), func(b *testing.B) {
				args := []any{"s", "g", "c", Milliseconds(time.Minute)}
				if layout == "flat" {
					args = append(args, ids...)
				} else {
					args = append(args, ids)
				}
				args = append(args, "IDLE", Milliseconds(time.Second), "JUSTID")
				b.ReportAllocs()
				if encode {
					_, size, _, _ := argsInfo(args)
					wire := make([]byte, 0, cmdSize("XCLAIM", size))
					for b.Loop() {
						total, _, flags, err := argsInfo(args)
						if err != nil {
							b.Fatal(err)
						}
						if err := checkArgs("XCLAIM", args, flags); err != nil {
							b.Fatal(err)
						}
						wire = appendCommand(wire[:0], "XCLAIM", total, args)
					}
					return
				}
				for b.Loop() {
					if err := checkArgs("XCLAIM", args, hasDuration); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
