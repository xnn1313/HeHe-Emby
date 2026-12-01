// Package memlimit applies the Go soft memory limit at runtime.
package memlimit

import (
	"runtime/debug"
	"sync/atomic"
)

var currentMB atomic.Int64

// Apply sets the soft memory limit in MiB and records it.
func Apply(mb int) {
	if mb <= 0 {
		mb = 2048
	}
	debug.SetMemoryLimit(int64(mb) << 20)
	currentMB.Store(int64(mb))
}

// Current returns the currently applied limit in MiB.
func Current() int { return int(currentMB.Load()) }
