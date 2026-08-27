//go:build !windows

package engine

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

type unixProcessTree struct {
	pgid int
}

func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func ownProcessTree(cmd *exec.Cmd) (processTree, error) {
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		return nil, err
	}
	return &unixProcessTree{pgid: pgid}, nil
}

func (p *unixProcessTree) Stop(grace time.Duration) error {
	_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-p.pgid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := syscall.Kill(-p.pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
