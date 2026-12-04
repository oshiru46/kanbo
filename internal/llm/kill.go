package llm

import (
	"os/exec"
	"runtime"
	"strconv"
	"time"
)

// killTree makes cancelling the command's context end the whole process tree. On Windows, killing only the
// CLI leaves what it started (shells, test runs) running on.
func killTree(cmd *exec.Cmd) *exec.Cmd {
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" && cmd.Process != nil {
			_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}
