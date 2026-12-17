package redisgo

import "time"

// Types of the caller's, for what a refusal says to write for a value of
// each: TestArgumentHints type-checks it, with this file.
type (
	testID     int64
	testStatus string
	testRaw    []byte
	testTTL    time.Duration
	testOctet  uint8
	testOctets []testOctet
	testPoint  struct{ X, Y int }
	testRatio  float32
	testFlag   bool
	testLoop   *testLoop
	testNames  []string
	testLevel  int
)

func (testLevel) String() string { return "level" }
func (testNames) String() string { return "names" }
