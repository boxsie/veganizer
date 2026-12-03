package main

import (
	"context"
	"maps"
	"os"
	"slices"
	"testing"
)

// stderrOf is what f writes to os.Stderr.
func stderrOf(t *testing.T, f func()) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	func() {
		was := os.Stderr
		defer func() { os.Stderr = was }()
		os.Stderr = out
		f()
	}()
	said, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(said)
}

func TestDispatchAttach(t *testing.T) {
	names := []string{"-demo", "channel", "install", "run", "setup", "version"}
	if got := slices.Sorted(maps.Keys(commands)); !slices.Equal(got, names) {
		t.Fatalf("commands = %q, want %q", got, names)
	}
	// the retired commands do nothing but say so, whatever follows them
	for _, name := range []string{"channel", "setup"} {
		var code int
		said := stderrOf(t, func() { code = commands[name]([]string{"-config", "seat.json"}) })
		if want := "veganizer is an app now: double-click it\n"; code != 2 || said != want {
			t.Errorf("seat %s = %d saying %q, want 2 and %q", name, code, said, want)
		}
	}

	var ran []string // what was run, in order, attaching included
	cmds := map[string]func([]string) int{}
	for _, name := range names {
		cmds[name] = func(args []string) int {
			ran = append(ran, append([]string{name}, args...)...)
			return 3
		}
	}
	was := served
	t.Cleanup(func() { served = was })
	served = func(context.Context) int {
		ran = append(ran, "served")
		return 4
	}

	type test struct {
		args []string
		ran  []string
		code int
	}
	tests := []test{
		{nil, []string{"bare"}, 5},
		{[]string{"app", "--serve"}, []string{"served"}, 4},
		{[]string{"app"}, nil, 2},
		{[]string{"app", "--serve", "more"}, nil, 2},
		{[]string{"nonsense"}, nil, 2},
	}
	for _, name := range names {
		// attached once, and before the command prints anything
		tests = append(tests, test{[]string{name, "-x"}, []string{"attach", name, "-x"}, 3})
	}
	for _, tc := range tests {
		ran = nil
		code := dispatch(tc.args,
			func() { ran = append(ran, "attach") },
			cmds,
			func() int {
				ran = append(ran, "bare")
				return 5
			})
		if code != tc.code || !slices.Equal(ran, tc.ran) {
			t.Errorf("dispatch(%q) = %d having run %q, want %d and %q", tc.args, code, ran, tc.code, tc.ran)
		}
	}
}
