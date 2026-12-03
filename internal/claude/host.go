// Package claude drives the claude command line program: it starts claude in a
// folder, writes user turns to its stdin, reads its stream-json replies as typed
// events, stops it and resumes the same conversation later. The command line and
// the stream-json line shapes are those observed with Claude Code 2.1.332.
package claude

import "veganizer/internal/machine"

// Host is what the driver asks of the computer it runs on; tests fake it.
type Host interface {
	// Find is where the program name is, and how to run it.
	Find(name string) (machine.Exe, error)
	// ChildEnv is the environment claude is started with.
	ChildEnv() []string
}

var _ Host = (*machine.Machine)(nil)
