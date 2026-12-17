package redisgo

// ScanKeysOption configures ScanKeys: WithMatch, WithCount, or WithType.
// Of an option given twice the last counts; a nil one is refused.
type ScanKeysOption interface {
	scanKeysOption()
}

// ScanOption configures ScanKeys, SScan, HScan, and ZScan: WithMatch or
// WithCount. WithType, which only SCAN takes, is a ScanKeysOption alone, and
// does not compile as a ScanOption.
type ScanOption interface {
	ScanKeysOption
	scanOption()
}

type (
	scanMatch string
	scanCount int64
	scanType  string
)

func (scanMatch) scanKeysOption() {}
func (scanMatch) scanOption()     {}
func (scanCount) scanKeysOption() {}
func (scanCount) scanOption()     {}
func (scanType) scanKeysOption()  {}

// WithMatch sends the MATCH pattern, which Redis applies to the elements of
// each page. The default, and an empty pattern, is none: every element.
func WithMatch(pattern string) ScanOption {
	return scanMatch(pattern)
}

// WithCount sends the COUNT hint, how much work Redis does for each page.
// The default, and zero, is none, which Redis takes as 10. A negative count
// is refused.
func WithCount(n int64) ScanOption {
	return scanCount(n)
}

// WithType sends the TYPE of the keys that ScanKeys yields, such as "string",
// "hash", "set", "zset", "list", or "stream". The default, and an empty type,
// is none: every key.
func WithType(typ string) ScanKeysOption {
	return scanType(typ)
}

// scanSpec is what the options of an iterator say, the last of each kind
// counting, and the refusal of a nil one, if any.
type scanSpec struct {
	match, typ string
	count      int64
	err        error
}

// scanSpecOf reads opts, by their types, so that they do not escape: the
// iterator keeps what they say, not them. It leaves the checks of what they
// say to options, so that the methods that call it stay small enough to be
// inlined, and with them the iterator into the range loop of the caller.
func scanSpecOf[O ScanKeysOption](opts []O) scanSpec {
	var s scanSpec
	for _, opt := range opts {
		switch o := any(opt).(type) {
		case scanMatch:
			s.match = string(o)
		case scanCount:
			s.count = int64(o)
		case scanType:
			s.typ = string(o)
		default:
			return scanSpec{err: errNilOption}
		}
	}
	return s
}

type scanOptions struct {
	tail    [6]any
	tailLen int
}

// options returns the arguments that s adds to each page, or its refusal.
func (s scanSpec) options() (scanOptions, error) {
	var so scanOptions
	if s.err != nil {
		return so, s.err
	}
	if s.count < 0 {
		return so, errScanCount
	}
	if len(s.match) > maxCmdLen || len(s.typ) > maxCmdLen {
		return so, errBulkTooLarge
	}
	if s.match != "" {
		so.tail[so.tailLen] = "MATCH"
		so.tail[so.tailLen+1] = s.match
		so.tailLen += 2
	}
	if s.count > 0 {
		so.tail[so.tailLen] = "COUNT"
		so.tail[so.tailLen+1] = s.count
		so.tailLen += 2
	}
	if s.typ != "" {
		so.tail[so.tailLen] = "TYPE"
		so.tail[so.tailLen+1] = s.typ
		so.tailLen += 2
	}
	return so, nil
}

// scanPages yields the items of each page that fetch returns, from cursor 0,
// until Redis returns cursor 0, fetch fails, which yields its error, or yield
// returns false. It gives the slice of a page, cleared, to the next to reuse.
func scanPages[T any](yield func(T, error) bool, fetch func(cursor uint64, dst []T) (uint64, []T, error)) {
	var cursor uint64
	var page []T
	for {
		next, items, err := fetch(cursor, page)
		if err != nil {
			var zero T
			yield(zero, err)
			return
		}
		page = items
		for _, item := range page {
			if !yield(item, nil) {
				return
			}
		}
		clear(page)
		if next == 0 {
			return
		}
		cursor = next
	}
}
