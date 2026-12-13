//go:build linux || darwin

package interactions

import "syscall"

// diskFree reports the bytes free to this user on the file system of dir.
func diskFree(dir string) (uint64, bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true, nil
}
