//go:build !linux && !darwin && !windows

package interactions

// diskFree cannot tell the free space here: the migration is not held back by it.
func diskFree(string) (uint64, bool, error) { return 0, false, nil }
