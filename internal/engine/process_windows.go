//go:build windows

package engine

import (
	"os/exec"
	"time"
)

// Windows Job Object ownership is added in the platform milestone. Keeping the
// implementation isolated here prevents Unix process-group assumptions from
// leaking into the engine.
func configureProcess(cmd *exec.Cmd) {}

func stopProcessTree(cmd *exec.Cmd, _ time.Duration) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
