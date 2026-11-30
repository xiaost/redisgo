module github.com/xiaost/redisgo/benchmarks

go 1.26.0

require (
	github.com/gomodule/redigo v1.9.3
	github.com/redis/go-redis/v9 v9.24.1
	github.com/redis/rueidis v1.0.80
	github.com/xiaost/redisgo v0.0.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/xiaost/redisgo => ..
