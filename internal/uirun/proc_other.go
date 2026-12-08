//go:build !unix

package uirun

import "os/exec"

// Elsewhere there are no process groups: a stop reaches the process started.
func setGroup(cmd *exec.Cmd) {}

func terminateGroup(cmd *exec.Cmd) { killGroup(cmd) }

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
