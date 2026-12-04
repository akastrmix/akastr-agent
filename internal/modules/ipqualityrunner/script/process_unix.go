package script

import (
	"os/exec"
	"syscall"
)

// unprivileged is nobody and nogroup on Debian. The pinned script puts what its
// data sources return into shell and awk code, so whoever controls a source
// can run commands in it: as nobody those cannot read the Agent's root-only
// identity, configuration or state, and the Agent service's sandbox still
// applies to them.
const unprivileged = 65534

// scriptCommand runs the script as nobody in its own process group, which
// terminateProcess ends as a whole.
func scriptCommand(scriptPath string, arguments ...string) *exec.Cmd {
	process := exec.Command("/bin/bash", append([]string{scriptPath}, arguments...)...)
	process.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Credential: &syscall.Credential{Uid: unprivileged, Gid: unprivileged},
	}
	return process
}

func terminateProcess(process *exec.Cmd) {
	if process.Process != nil {
		_ = syscall.Kill(-process.Process.Pid, syscall.SIGKILL)
	}
}
