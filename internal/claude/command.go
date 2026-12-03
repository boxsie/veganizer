package claude

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"veganizer/internal/machine"
	"veganizer/internal/winexec"
)

// waitDelay is how long a claude that was killed or has exited still has to
// close its output, so a child it left behind can't hang the caller.
// Provisional.
const waitDelay = 5 * time.Second

// command is the child that runs exe with args in dir. Every claude the driver
// starts is built here, the probes included.
func command(ctx context.Context, exe machine.Exe, args []string, dir string, env []string) (*exec.Cmd, error) {
	if len(exe.Argv) == 0 {
		return nil, fmt.Errorf("no way to run %q", exe.Path)
	}
	c, err := winexec.Command(ctx, exe.Argv, args)
	if err != nil {
		return nil, err
	}
	c.Dir = dir
	c.Env = env
	c.WaitDelay = waitDelay
	return c, nil
}
