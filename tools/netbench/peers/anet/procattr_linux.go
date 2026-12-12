//go:build linux

package main

import "syscall"

// childAttr puts a child (anet, anet-hub) in its own process group and asks
// the kernel to send it SIGTERM when this process dies without stopping it,
// so that no child outlives the bench peer. Stop and the end of standard
// input remain the normal paths.
func childAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
