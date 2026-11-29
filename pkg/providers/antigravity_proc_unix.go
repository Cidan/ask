//go:build !windows

package providers

import (
	"os"
	"os/exec"
	"syscall"
)

// agySetProcessGroup starts the child in a process group of its own, so
// stopping it also stops the helpers agy starts.
func agySetProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func agyInterruptProcess(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Signal(os.Interrupt)
}

func agyKillProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		return p.Kill()
	}
	return nil
}
