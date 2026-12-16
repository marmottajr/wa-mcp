//go:build linux

package mcpserver

import "syscall"

// freeBytes: Bavail × Frsize (on Linux, Blocks/Bavail are in units of f_frsize, not f_bsize).
func freeBytes(s *syscall.Statfs_t) float64 { return float64(s.Bavail) * float64(s.Frsize) }
