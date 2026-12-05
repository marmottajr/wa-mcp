//go:build !linux

package mcpserver

import "syscall"

func freeBytes(s *syscall.Statfs_t) float64 { return float64(s.Bavail) * float64(s.Bsize) }
