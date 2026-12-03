//go:build !windows

package winexec

import "os/exec"

// setCmdLine does nothing: only windows starts a program from one command line.
func setCmdLine(*exec.Cmd, string) {}
