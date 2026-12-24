//go:build !windows

package main

import "time"

type instant = time.Time

func now() instant                      { return time.Now() }
func since(start instant) time.Duration { return time.Since(start) }
