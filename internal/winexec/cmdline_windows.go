//go:build windows

package winexec

import (
	"os/exec"
	"syscall"
)

// setCmdLine hands windows the command line as written, in place of the one go
// would build from c.Args.
func setCmdLine(c *exec.Cmd, line string) {
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
}
