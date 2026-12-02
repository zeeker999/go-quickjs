//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || (linux && arm64))

package jit

// writeWindows is false: code is written by pages made writable
// (protectCode), and pages as mapped are writable already.
const writeWindows = false

// chunkBytes is Windows' allocation granularity (arena.go).
const chunkBytes = 64 << 10
