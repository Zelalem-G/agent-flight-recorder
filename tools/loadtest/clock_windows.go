package main

import (
	"syscall"
	"time"
	"unsafe"
)

// Go's own clock on Windows can advance in steps of about half a millisecond,
// which is longer than a local request takes. The performance counter does not.
var (
	kernel32  = syscall.NewLazyDLL("kernel32.dll")
	counter   = kernel32.NewProc("QueryPerformanceCounter")
	frequency = func() int64 {
		var f int64
		kernel32.NewProc("QueryPerformanceFrequency").Call(uintptr(unsafe.Pointer(&f)))
		return f
	}()
)

type instant int64

func now() instant {
	var c int64
	counter.Call(uintptr(unsafe.Pointer(&c)))
	return instant(c)
}

func since(start instant) time.Duration {
	return time.Duration(float64(now()-start) / float64(frequency) * float64(time.Second))
}
