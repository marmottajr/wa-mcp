//go:build linux

package mcpserver

import "syscall"

// freeBytes: Bavail × Frsize (em Linux, Blocks/Bavail vêm em unidades de f_frsize, não de f_bsize).
func freeBytes(s *syscall.Statfs_t) float64 { return float64(s.Bavail) * float64(s.Frsize) }
