package benchmarks

import (
	"bufio"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func goRedisReadme(ctx context.Context, rdb *redis.Client, err error) {
	_ = redis.NewClient(&redis.Options{Addr: "localhost:6379", DB: 1})
	_, _ = rdb.Get(ctx, "key").Result()
	_ = errors.Is(err, redis.Nil)
	_, _ = rdb.Get(ctx, "n").Int64()
	_ = rdb.Set(ctx, "key", "value", time.Minute).Err()
	_, _ = rdb.SetNX(ctx, "lock", "owner", 30*time.Second).Result()
	_, _ = rdb.Del(ctx, "a", "b").Result()
	_, _ = rdb.Incr(ctx, "n").Result()
	_, _ = rdb.Expire(ctx, "key", time.Minute).Result()
	_, _ = rdb.TTL(ctx, "key").Result()
	_, _ = rdb.HSet(ctx, "user", "name", "ann", "age", 30).Result()
	_, _ = rdb.HGetAll(ctx, "user").Result()
	_, _ = rdb.MGet(ctx, "a", "b").Result()
	_, _ = rdb.LPush(ctx, "queue", "a", "b").Result()
	_, _ = rdb.BLPop(ctx, 0, "queue").Result()
	_, _ = rdb.ZAdd(ctx, "rank", redis.Z{Score: 1, Member: "ann"}).Result()
	_, _ = rdb.ZRangeWithScores(ctx, "rank", 0, -1).Result()
	_, _ = rdb.Publish(ctx, "events", "hi").Result()
	pubsub := rdb.Subscribe(ctx, "events")
	_, _ = pubsub.ReceiveMessage(ctx)
	{
		fn := func(pipe redis.Pipeliner) error { return pipe.Incr(ctx, "n").Err() }
		_, _ = rdb.Pipelined(ctx, fn)
		_, _ = rdb.TxPipelined(ctx, fn)
	}
	{
		fn := func(tx *redis.Tx) error { return nil }
		_ = rdb.Watch(ctx, fn, "balance")
	}
	_ = errors.Is(err, redis.TxFailedErr)
	const src = `return redis.call("SET", KEYS[1], ARGV[1])`
	_, _ = rdb.Eval(ctx, src, []string{"key"}, "arg").Result()
	_, _ = redis.NewScript(src).Run(ctx, rdb, []string{"key"}, "arg").Result()
	_ = rdb.Scan(ctx, 0, "user:*", 100).Iterator()
	_, _ = rdb.Do(ctx, "BF.ADD", "visitors", "ann").Bool()
}

func TestReadmeGoRedis(t *testing.T) {
	readme, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	body := oneSpace(funcBody(t, "readme_test.go", "goRedisReadme"))
	span := regexp.MustCompile("`([^`]+)`")
	rows, in := 0, false
	for n, line := range strings.Split(string(readme), "\n") {
		switch {
		case strings.HasPrefix(line, "## "):
			in = line == "## Coming from go-redis"
		case in && strings.HasPrefix(line, "| `"):
			rows++
			for _, m := range span.FindAllStringSubmatch(strings.SplitN(line, " | ", 2)[0], -1) {
				if !strings.Contains(body, oneSpace(m[1])) {
					t.Errorf("README.md:%d: `%s` is not part of the body of goRedisReadme", n+1, m[1])
				}
			}
		}
	}
	if rows == 0 {
		t.Fatal(`README.md has no table under "## Coming from go-redis"`)
	}
}

func funcBody(t *testing.T, path, name string) string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == name {
			return string(src[fset.Position(fn.Body.Lbrace).Offset+1 : fset.Position(fn.Body.Rbrace).Offset])
		}
	}
	t.Fatalf("%s has no function %s", path, name)
	return ""
}

func oneSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestGoRedisAsReadmeSays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("retries", func(t *testing.T) {
		cmds := runScripted(t, func(c []string) string {
			if strings.EqualFold(c[0], "INCR") {
				return ""
			}
			return "+OK\r\n"
		}, func(rdb *redis.Client) {
			if rdb.Incr(ctx, "n").Err() == nil {
				t.Fatal("INCR on closed connection: no error")
			}
		})
		if len(cmds) != 4 {
			t.Errorf("INCR sent %d times, want 4", len(cmds))
		}
	})
	t.Run("Do duration", func(t *testing.T) {
		cmds := runScripted(t, nil, func(rdb *redis.Client) { must(rdb.Do(ctx, "SET", "k", "v", "EX", time.Minute).Err()) })
		if got := strings.Join(cmds[len(cmds)-1], " "); got != "SET k v EX 60000000000" {
			t.Errorf("sent %q", got)
		}
	})
	t.Run("Set PX fallback", func(t *testing.T) {
		cmds := runScripted(t, nil, func(rdb *redis.Client) { must(rdb.Set(ctx, "k", "v", 1500*time.Millisecond).Err()) })
		if got := strings.ToUpper(strings.Join(cmds[len(cmds)-1], " ")); got != "SET K V PX 1500" {
			t.Errorf("sent %q", got)
		}
	})
	t.Run("Script EVALSHA fallback", func(t *testing.T) {
		cmds := runScripted(t, func(c []string) string {
			if strings.EqualFold(c[0], "EVALSHA") {
				return "-NOSCRIPT No matching script. Please use EVAL.\r\n"
			}
			return "+OK\r\n"
		}, func(rdb *redis.Client) {
			must(redis.NewScript(`return redis.call("SET", KEYS[1], ARGV[1])`).Run(ctx, rdb, []string{"key"}, "arg").Err())
		})
		if len(cmds) != 2 || !strings.EqualFold(cmds[0][0], "EVALSHA") || !strings.EqualFold(cmds[1][0], "EVAL") {
			t.Errorf("sent %v", cmds)
		}
	})
}

func runScripted(t *testing.T, reply func([]string) string, fn func(*redis.Client)) [][]string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var cmds [][]string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for r := bufio.NewReader(c); ; {
					cmd, err := readCommand(r)
					if err != nil {
						return
					}
					out := "+OK\r\n"
					switch strings.ToUpper(cmd[0]) {
					case "HELLO":
						out = "-ERR unknown command 'HELLO'\r\n"
					case "CLIENT":
					default:
						mu.Lock()
						cmds = append(cmds, cmd)
						mu.Unlock()
						if reply != nil {
							if out = reply(cmd); out == "" {
								return
							}
						}
					}
					if _, err := io.WriteString(c, out); err != nil {
						return
					}
				}
			}()
		}
	}()
	rdb := redis.NewClient(&redis.Options{Addr: ln.Addr().String()})
	defer rdb.Close()
	fn(rdb)
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(cmds)
}

func readCommand(r *bufio.Reader) ([]string, error) {
	line := func(prefix byte) (int, error) {
		s, err := r.ReadString('\n')
		if err != nil || len(s) < 3 || s[0] != prefix {
			return 0, errors.New("bad RESP")
		}
		return strconv.Atoi(s[1 : len(s)-2])
	}
	n, err := line('*')
	if err != nil || n < 1 {
		return nil, errors.New("no command")
	}
	cmd := make([]string, n)
	for i := range cmd {
		size, err := line('$')
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		cmd[i] = string(buf[:size])
	}
	return cmd, nil
}
