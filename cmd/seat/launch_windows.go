//go:build windows

package main

import "context"

// bareApp is what bare `seat`, or a double-click, does: on windows the program
// started with no arguments is the app itself.
func bareApp(string) func(context.Context) int {
	return runApp
}
