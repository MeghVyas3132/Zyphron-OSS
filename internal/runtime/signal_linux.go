package runtime

import (
	"bytes"
	"fmt"
	"os"
	"syscall"
)

var signals = map[string]syscall.Signal{"KILL": syscall.SIGKILL, "STOP": syscall.SIGSTOP, "CONT": syscall.SIGCONT}

// signalProcess signals process pid if it is container id's. With a remote
// Docker the number means another process here, or none.
func signalProcess(pid int, id, signal string) bool {
	sig, ok := signals[signal]
	if !ok || pid <= 1 {
		return false
	}
	group, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	return err == nil && bytes.Contains(group, []byte(id)) && syscall.Kill(pid, sig) == nil
}
