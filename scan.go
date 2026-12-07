package redisgo

import "errors"

type scanOptKind uint8

const (
	scanOptNone scanOptKind = iota
	scanOptMatch
	scanOptCount
	scanOptType
)

// ScanOption configures ScanKeys, SScan, HScan, and ZScan iterators.
type ScanOption struct {
	kind scanOptKind
	str  string
	num  int64
}

// WithMatch filters iterated elements using Redis MATCH pattern. An empty
// pattern does not filter.
func WithMatch(pattern string) ScanOption {
	return ScanOption{kind: scanOptMatch, str: pattern}
}

// WithCount sets the Redis COUNT hint per page.
func WithCount(n int64) ScanOption {
	return ScanOption{kind: scanOptCount, num: n}
}

// WithType filters keys by Redis data type (for example "string", "hash",
// "set", "zset", "list", "stream"). Only supported by ScanKeys.
func WithType(typ string) ScanOption {
	return ScanOption{kind: scanOptType, str: typ}
}

type scanOptions struct {
	tail    [6]any
	tailLen int
}

func buildScanOptions(opts []ScanOption, allowType bool) (scanOptions, error) {
	var (
		match    string
		hasMatch bool
		count    int64
		hasCount bool
		typ      string
		hasType  bool
	)
	for _, opt := range opts {
		switch opt.kind {
		case scanOptNone:
		case scanOptMatch:
			match = opt.str
			hasMatch = opt.str != ""
		case scanOptCount:
			if opt.num < 0 {
				return scanOptions{}, errors.New("redisgo: negative SCAN COUNT")
			}
			count = opt.num
			hasCount = opt.num > 0
		case scanOptType:
			if opt.str != "" && !allowType {
				return scanOptions{}, errors.New("redisgo: WithType is only supported by ScanKeys")
			}
			typ = opt.str
			hasType = opt.str != ""
		}
	}
	var so scanOptions
	if hasMatch {
		so.tail[so.tailLen] = "MATCH"
		so.tail[so.tailLen+1] = match
		so.tailLen += 2
	}
	if hasCount {
		so.tail[so.tailLen] = "COUNT"
		so.tail[so.tailLen+1] = count
		so.tailLen += 2
	}
	if hasType {
		so.tail[so.tailLen] = "TYPE"
		so.tail[so.tailLen+1] = typ
		so.tailLen += 2
	}
	return so, nil
}
