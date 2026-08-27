//go:build !windows

package engine

import "syscall"

func reapPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return nil
	}
	return syscall.Kill(-pgid, syscall.SIGKILL)
}
