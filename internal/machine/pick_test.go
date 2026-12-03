package machine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestPickFolder(t *testing.T) {
	zenity := Cmd{Name: "zenity", Args: []string{"--file-selection", "--directory"}}
	kdialog := Cmd{Name: "kdialog", Args: []string{"--getexistingdirectory"}}
	exit1 := &ExitError{Code: 1}
	for _, tc := range []struct {
		name, goos string
		onPath     []string
		want       Cmd
		out        string // on success
		picked     string
		cancelOut  string // a cancel's output
		cancel     error  // what a cancel ends with
	}{
		{"darwin", "darwin", nil,
			Cmd{Name: "osascript", Args: []string{
				"-e", "try",
				"-e", "return POSIX path of (choose folder)",
				"-e", "on error number -128",
				"-e", `return ""`,
				"-e", "end try",
			}},
			"/Users/sam/café/\n", "/Users/sam/café/",
			"\n", nil}, // the script catches the cancel
		{"windows", "windows", nil,
			Cmd{Name: "powershell", Args: []string{"-NoProfile", "-STA", "-Command",
				"[Console]::OutputEncoding=[Text.Encoding]::UTF8; " +
					"Add-Type -AssemblyName System.Windows.Forms; $d = New-Object System.Windows.Forms.FolderBrowserDialog; " +
					"if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }"}},
			`C:\Users\sam\café ü 店`, `C:\Users\sam\café ü 店`,
			"", nil},
		{"linux with zenity", "linux", []string{"zenity", "kdialog"}, zenity,
			"/home/sam/shop\n", "/home/sam/shop", "", exit1},
		{"linux with kdialog", "linux", []string{"kdialog"}, kdialog,
			"/home/sam/shop\n", "/home/sam/shop", "", exit1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pick := func(out string, runErr error) (string, error) {
				t.Helper()
				f := newFake(tc.goos)
				delete(f.env, "SHELL")
				f.environ = []string{"ANTHROPIC_API_KEY=sk-test", "LANG=C"}
				for _, name := range tc.onPath {
					f.onPath[name] = "/usr/bin/" + name
				}
				f.run.answer = func(Cmd) ([]byte, error) { return []byte(out), runErr }
				m := f.machine()
				got, err := m.PickFolder(context.Background())
				want := tc.want
				want.Env = m.ChildEnv()
				if !reflect.DeepEqual(f.run.calls, []Cmd{want}) {
					t.Errorf("ran %+v\nwant %+v", f.run.calls, want)
				}
				return got, err
			}

			if got, err := pick(tc.out, nil); got != tc.picked || err != nil {
				t.Errorf("picked: %q, %v; want %q", got, err, tc.picked)
			}
			if got, err := pick(tc.cancelOut, tc.cancel); got != "" || err != nil {
				t.Errorf("cancelled: %q, %v; want nothing", got, err)
			}
			// Exit 1 saying nothing is a cancel, except to powershell.
			if tc.goos != "windows" {
				if got, err := pick("", exit1); got != "" || err != nil {
					t.Errorf("exit 1: %q, %v; want nothing", got, err)
				}
			}
			const stderr = "cannot open display"
			failures := []error{
				&ExitError{Code: 1, Stderr: stderr},
				&ExitError{Code: 2, Stderr: "broke"},
				errors.New("didn't start"),
			}
			if tc.goos == "windows" {
				failures = append(failures, exit1)
			}
			for _, failure := range failures {
				got, err := pick("", failure)
				if got != "" || !errors.Is(err, failure) {
					t.Errorf("failed: %q, %v; want %v", got, err, failure)
					continue
				}
				var exit *ExitError
				if errors.As(failure, &exit) && !strings.Contains(err.Error(), exit.Stderr) {
					t.Errorf("failed: %v; want it to say %q", err, exit.Stderr)
				}
			}
		})
	}
}

func TestWindowsPickerWritesUTF8(t *testing.T) {
	set := strings.Index(windowsPicker, "[Console]::OutputEncoding=[Text.Encoding]::UTF8")
	write := strings.Index(windowsPicker, "[Console]::Out.Write(")
	if set < 0 || write < 0 || set > write {
		t.Errorf("want the encoding set before the path is written: %s", windowsPicker)
	}
}

func TestPickFolderWithoutAPicker(t *testing.T) {
	f := newFake("linux")
	got, err := f.machine().PickFolder(context.Background())
	if got != "" || err == nil || !strings.Contains(err.Error(), "zenity") || !strings.Contains(err.Error(), "kdialog") {
		t.Errorf("PickFolder = %q, %v; want an error naming zenity and kdialog", got, err)
	}
	if len(f.run.calls) != 0 {
		t.Errorf("ran %+v", f.run.calls)
	}
}
