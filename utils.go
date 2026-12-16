package redisgo

import "unsafe"

// ss converts b to a string without copying.
// The caller must not modify b afterwards.
func ss(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// sb converts s to a byte slice without copying.
// The caller must not modify the returned slice.
func sb(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
