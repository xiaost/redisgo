package redisgo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// marker stands for a key, a value, a reply, or a password: no error made
// in this package shows it.
const marker = "s3cr3t-MARKER"

func checkNoMarker(t *testing.T, name string, err error) {
	t.Helper()
	var re RedisError
	switch {
	case err == nil:
		t.Errorf("%s: no error", name)
	case errors.As(err, &re):
		t.Errorf("%s: an error of Redis, which this test does not mean to make: %v", name, err)
	case strings.Contains(err.Error(), "MARKER"):
		t.Errorf("%s: the error shows what it was given: %v", name, err)
	}
}

func replyErr[T any](fn func(*Reply) (T, error)) func(*Reply) error {
	return func(r *Reply) error { _, err := fn(r); return err }
}

func TestRefusalsShowNoValues(t *testing.T) {
	ctx := context.Background()
	conn := func() *Conn { return newTestConn("+OK\r\n", 0) }
	cli := openDialClient(t, func(context.Context) (*Conn, error) { return conn(), nil })
	refused := map[string]error{}
	for name, cmd := range map[string]Command{
		"named string": Cmd("SET", marker, testStatus(marker)), "named bytes": Cmd("SET", marker, testRaw(marker)),
		"map": Cmd("HSET", marker, map[string]string{marker: marker}), "map in []any": Cmd("HSET", marker, []any{marker, map[string]any{marker: marker}}),
		"struct": Cmd("SET", marker, struct{ V string }{marker}), "pointer": Cmd("SET", marker, new(string)),
		"nil": Cmd("SET", marker, nil), "Optional": Cmd("SET", marker, Optional[string]{Value: marker, Valid: true}),
		"error": Cmd("SET", marker, errors.New(marker)), "time.Duration": Cmd("SET", marker, marker, "EX", time.Second),
		"whole seconds": Cmd("EXPIRE", marker, Seconds(1500*time.Millisecond)), "sub-ms seconds": Cmd("EXPIRE", marker, Seconds(60)),
		"sub-ms millis": Cmd("PEXPIRE", marker, Milliseconds(60)), "cmd whitespace": Cmd("SET " + marker + " val"),
		"blocking unbounded": Cmd("BLPOP", marker, 0).Blocking(), "MULTI": Cmd("MULTI", marker),
		"WATCH": Cmd("WATCH", marker), "SUBSCRIBE": Cmd("SUBSCRIBE", marker), "HELLO 3": Cmd("HELLO", 3, "AUTH", marker, marker),
		"CLIENT REPLY": Cmd("CLIENT", "REPLY", "OFF", marker), "CLIENT REPLY bytes": Cmd("CLIENT", []byte("REPLY"), []byte("SKIP"), marker),
		"deep":         Cmd("SET", marker, []any{[]any{[]any{[]any{[]any{[]any{[]any{[]any{[]any{marker}}}}}}}}}),
		"zero Command": {}, "script argument": NewScript("return 1").Cmd([]string{marker}, testStatus(marker)),
		"over 512M elements": Cmd("MGET", marker, bigArgDAG()),
	} {
		refused[name] = conn().Exec(ctx, cmd)
	}
	for name, cmd := range map[string]Command{
		"SELECT": Cmd("SELECT", marker), "AUTH": Cmd("AUTH", marker, marker),
		"HELLO": Cmd("HELLO", 2, "AUTH", marker, marker), "CLIENT SETNAME": Cmd("CLIENT", "SETNAME", marker),
		"CLIENT KILL": Cmd("CLIENT", "KILL", "ID", marker), "WAIT": Cmd("WAIT", 1, 0),
	} {
		refused["Client "+name] = cli.Exec(ctx, cmd)
	}
	var s string
	var small int32
	refused["Scan destination"] = conn().Scan(ctx, Cmd("GET", marker), &small)
	refused["Scan nil pointer"] = conn().Scan(ctx, Cmd("GET", marker), &s, (*string)(nil))
	refused["Tx RESET"] = conn().Tx(ctx, func(tx Tx) error { tx.Send(Cmd("RESET")); return nil })
	refused["ExecScan count"] = conn().Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", marker)); return tx.ExecScan() })
	refused["Watch inside Watch"] = conn().Watch(ctx, []string{marker}, func(c *Conn) error { return c.Watch(ctx, []string{marker}, func(*Conn) error { return nil }) })
	refused["RESET in Watch"] = conn().Watch(ctx, []string{marker}, func(c *Conn) error { return c.Exec(ctx, Cmd("RESET")) })
	refused["Pipeline Send"] = conn().Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("SET", marker, testStatus(marker))); return nil })
	_, refused["dialer and password"] = Open("", WithDialer(func(context.Context) (*Conn, error) { return conn(), nil }), WithPassword(marker))
	for _, raw := range []string{
		"user:" + marker + "@localhost:6379", marker + "@localhost", "localhost:6379?password=" + marker,
		"redis://user:" + marker + "@localhost:6379", marker, "localhost:" + marker + "?db=1",
		"/run/" + marker + ".sock", "unix:/" + marker, "rediss:" + marker + ":" + marker, "tcp://" + marker + ":6379",
		"localhost:6379," + marker, "::" + marker,
	} {
		_, refused["Open "+raw] = Open(raw)
		_, refused["Dial "+raw] = Dial(ctx, raw)
	}
	for _, raw := range []string{
		"redis://user:" + marker + "@localhost:port", "redis://user:" + marker + "@::1", "redis://user:" + marker + "#@localhost",
		"redis://user:" + marker + "%@localhost", "redis://localhost:6379/" + marker, "redis://localhost:6379?db=" + marker,
		"redis://localhost:6379?" + marker + "=1", "unix://user:" + marker + "@host/run/redis.sock", marker + "://localhost",
		"redis://user:" + marker + "@local host:6379", "redis://user:" + marker + "@[::1:6379", "redis://" + marker + "\n",
		"redis://user:" + marker + "@host1:6379,host2:6379", "unix:///run/" + marker + "#1.sock", "unix://",
	} {
		_, refused["OpenURL "+raw] = OpenURL(raw)
		_, refused["DialURL "+raw] = DialURL(ctx, raw)
	}
	for name, err := range refused {
		if !errors.Is(err, ErrInvalidArgument) && !errors.Is(err, ErrClosed) {
			t.Errorf("%s: not a refusal: %v", name, err)
		}
		checkNoMarker(t, name, err)
	}
}

func TestMismatchesShowNoReplies(t *testing.T) {
	ctx, m := context.Background(), tstr(marker)
	getters := map[string]func(*Reply) error{
		"OK": replyErr((*Reply).OK), "Bytes": replyErr((*Reply).Bytes), "String": replyErr((*Reply).String),
		"Int64": replyErr((*Reply).Int64), "Int": replyErr((*Reply).Int), "Uint64": replyErr((*Reply).Uint64),
		"Float64": replyErr((*Reply).Float64), "Bool": replyErr((*Reply).Bool), "Array": replyErr((*Reply).Array),
		"BytesSlice": replyErr((*Reply).BytesSlice), "Strings": replyErr((*Reply).Strings),
		"Ints": replyErr((*Reply).Ints), "Int64s": replyErr((*Reply).Int64s), "Uint64s": replyErr((*Reply).Uint64s),
		"Float64s": replyErr((*Reply).Float64s), "Bools": replyErr((*Reply).Bools),
		"StringMap": replyErr((*Reply).StringMap), "Int64Map": replyErr((*Reply).Int64Map), "Float64Map": replyErr((*Reply).Float64Map),
	}
	for name, dst := range map[string]any{
		"string": new(string), "[]byte": new([]byte), "int": new(int), "int64": new(int64), "uint64": new(uint64),
		"float64": new(float64), "bool": new(bool), "Optional[string]": new(Optional[string]), "Optional[int64]": new(Optional[int64]),
		"[]string": new([]string), "[][]byte": new([][]byte), "[]int64": new([]int64), "[]float64": new([]float64), "[]bool": new([]bool),
		"[]Optional[string]": new([]Optional[string]), "map[string]string": new(map[string]string), "map[string]int64": new(map[string]int64),
		"map[string]float64": new(map[string]float64), "[]FieldValue": new([]FieldValue), "[]ZMember": new([]ZMember),
	} {
		getters["Scan "+name] = func(r *Reply) error { return r.Scan(dst) }
		getters["Scan "+name+" second"] = func(r *Reply) error { return r.Scan(nil, dst) }
		getters["Scan "+name+" of three"] = func(r *Reply) error { return r.Scan(nil, nil, dst) }
		getters["ScanElements "+name] = func(r *Reply) error { return r.ScanElements(dst) }
	}
	var i64 int64
	for name, wire := range map[string]string{
		"simple string": "+" + marker + "\r\n", "bulk string": m, "array": "*3\r\n" + m + m + m,
		"array of one": "*1\r\n" + m, "array with nil": "*2\r\n" + m + "$-1\r\n",
		"nested array": "*2\r\n*2\r\n" + m + m + "*2\r\n" + m + m, "array of arrays": "*1\r\n*3\r\n" + m + m + m,
		"pairs": "*4\r\n" + m + m + m + m, "pairs with nil": "*4\r\n" + m + "$-1\r\n" + m + "$-1\r\n",
		"page": "*2\r\n" + m + "*1\r\n" + m, "page of non-array": "*2\r\n" + tstr("0") + m,
		"number-like": tstr("1" + marker), "float-like": tstr("1.5" + marker), "large integer": ":9223372036854775807\r\n",
	} {
		c := newTestConn(wire, 0)
		mustNoErr(t, c.WithReply(ctx, Cmd("GET", marker), func(r *Reply) error {
			for gName, get := range getters {
				if err := get(r); err != nil {
					checkNoMarker(t, name+": "+gName, err)
				}
			}
			return nil
		}))
		for gName, err := range map[string]error{
			"ScanPage":   func() error { _, _, err := c.ScanPage(ctx, Cmd("SCAN", 0)); return err }(),
			"LoadScript": c.LoadScript(ctx, NewScript(marker)), "ScanKeys": firstErr(c.ScanKeys(ctx)),
			"HScan": firstErr(c.HScan(ctx, marker)), "ZScan": firstErr(c.ZScan(ctx, marker)),
			"RecvScan": c.Pipeline(ctx, func(p Pipeline) error { p.Send(Cmd("GET", marker)); return p.RecvScan(&i64) }),
		} {
			if err != nil {
				checkNoMarker(t, name+": "+gName, err)
			}
		}
		for _, opt := range []DialOption{WithPassword(marker), WithClientName(marker), WithDB(1)} {
			_, err := Dial(ctx, "localhost:6379", opt, netDialConn(&FakeConn{reply: []byte(wire)}))
			checkNoMarker(t, "handshake "+name, err)
		}
		cli := openDialClient(t, func(context.Context) (*Conn, error) { return newTestConn(wire, 0), nil })
		_, err := cli.Subscribe(ctx, marker)
		checkNoMarker(t, "Subscribe "+name, err)
		checkNoMarker(t, "Monitor "+name, firstErr(cli.Monitor(ctx)))
		checkNoMarker(t, "Tx MULTI "+name, cli.Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", marker)); return nil }))
		cli.Close()
		checkNoMarker(t, "Tx QUEUED "+name, newTestConn("+OK\r\n"+wire, 0).Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", marker)); return nil }))
		checkNoMarker(t, "Tx EXEC "+name, newTestConn("+OK\r\n+QUEUED\r\n"+wire, 0).Tx(ctx, func(tx Tx) error { tx.Send(Cmd("GET", marker)); return tx.ExecScan(&i64) }))
	}
	for name, push := range map[string]string{
		"nil channel": tcmd(tstr("message"), "$-1\r\n", m), "nil payload": tcmd(tstr("message"), tstr(marker), "$-1\r\n"),
		"array payload": tcmd(tstr("message"), tstr(marker), "*1\r\n"+m), "pmessage": tcmd(tstr("pmessage"), m, "*1\r\n"+m, m),
	} {
		cli, _, pushes := pubsubClient(t, tconfirm("subscribe", marker), 0)
		sub, err := cli.Subscribe(ctx, marker)
		mustNoErr(t, err)
		if name == "nil channel" {
			checkNoMarker(t, "Unsubscribe all", sub.Unsubscribe(ctx))
		}
		go func() { pushes <- push }()
		if _, err = sub.Receive(ctx); err != ErrProtocol {
			t.Errorf("Receive %s: got %v", name, err)
		}
		checkNoMarker(t, "Receive "+name, err)
		sub.Close()
		close(pushes)
	}
}
