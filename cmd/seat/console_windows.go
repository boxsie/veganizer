//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// attachParentProcess is ATTACH_PARENT_PROCESS, (DWORD)-1.
const attachParentProcess = ^uint32(0)

// attachConsole makes what is printed show in the terminal this was run from. A
// release build is a windows GUI program, which starts with no console. Output
// that is already redirected or piped is left alone, and so is everything when
// there is no console to attach to.
func attachConsole() {
	if out, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil && out != 0 {
		// a value that names no file, pipe or console is not somewhere to print
		if kind, _ := windows.GetFileType(out); kind != windows.FILE_TYPE_UNKNOWN {
			return
		}
	}
	attach := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole")
	if ok, _, _ := attach.Call(uintptr(attachParentProcess)); ok == 0 {
		return
	}
	console, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	os.Stdout, os.Stderr = console, console
}
