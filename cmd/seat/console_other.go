//go:build !windows

package main

// attachConsole does nothing here: only a windows GUI program starts without the
// terminal it was run from.
func attachConsole() {}
