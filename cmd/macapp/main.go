// Command macapp packs a mac binary into a zip holding veganizer.app
// (scripts/build.sh).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"veganizer/internal/macapp"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// run is the command; it returns the exit code.
func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("macapp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	exe := fs.String("exe", "", "the mac binary to pack")
	version := fs.String("version", "", "the version the app is labelled")
	out := fs.String("out", "", "the zip to write")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *exe == "" || *version == "" || *out == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: macapp -exe <path> -version <v> -out <zip>")
		return 2
	}
	if err := pack(*exe, *version, *out); err != nil {
		fmt.Fprintf(stderr, "macapp: %v\n", err)
		return 1
	}
	return 0
}

// pack writes the zip at out. A failure leaves nothing there.
func pack(exe, version, out string) error {
	binary, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	if err := errors.Join(macapp.Write(f, binary, version), f.Close()); err != nil {
		return errors.Join(err, os.Remove(out))
	}
	return nil
}
