//go:build !linux

package main

import "syscall"

// childAttr has no parent-death signal outside Linux; stop and the end of
// standard input end the children.
func childAttr() *syscall.SysProcAttr { return nil }
