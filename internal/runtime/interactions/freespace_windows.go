//go:build windows

package interactions

import "golang.org/x/sys/windows"

// diskFree reports the bytes free to this user on the volume of dir.
func diskFree(dir string) (uint64, bool, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, false, err
	}
	return free, true, nil
}
