//go:build !linux && !darwin

// Package diskspace measures file systems. Callers treat ok=false as unknown,
// never as a full or an empty disk.
package diskspace

// Of cannot measure a filesystem on this platform.
func Of(string) (free, total uint64, ok bool) { return 0, 0, false }
