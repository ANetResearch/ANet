//go:build linux

package main

import "syscall"

// childAttr asks the kernel to send SIGTERM to easytier-core when this
// process dies without stopping it (for example when it is killed). It is a
// safety net; stop and the end of standard input are the normal paths.
func childAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
