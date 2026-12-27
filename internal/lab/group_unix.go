//go:build !windows

package lab

import "syscall"

// ownGroup keeps the Ctrl-C of a terminal away from a command that has to finish.
func ownGroup() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }
