//go:build windows

package providers

import (
	"os"
	"os/exec"
)

func agySetProcessGroup(cmd *exec.Cmd) {}

// agyInterruptProcess kills the child: Windows has no SIGINT to deliver to
// another process, and a killed child's conversation resumes all the same.
func agyInterruptProcess(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Kill()
}

func agyKillProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return p.Kill()
}
