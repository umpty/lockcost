package lab

import "syscall"

// ownGroup keeps the Ctrl-C of a console away from a command that has to finish.
func ownGroup() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
