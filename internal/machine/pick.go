package machine

import (
	"context"
	"errors"
	"strings"
)

// windowsPicker writes the chosen folder, and nothing when the dialog is
// cancelled. The dialog needs powershell's -STA. Without setting the encoding,
// redirected output is in the OEM code page, which mangles non-ASCII paths.
const windowsPicker = `[Console]::OutputEncoding=[Text.Encoding]::UTF8; ` +
	`Add-Type -AssemblyName System.Windows.Forms; ` +
	`$d = New-Object System.Windows.Forms.FolderBrowserDialog; ` +
	`if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }`

// macScript is the AppleScript picker, a line each. Left alone, a cancel is
// error -128, which osascript writes to stderr like any failure, so the script
// catches that one and returns nothing.
var macScript = []string{
	"try",
	"return POSIX path of (choose folder)",
	"on error number -128",
	`return ""`,
	"end try",
}

// PickFolder shows the OS folder picker and returns the folder chosen, or "" and
// no error when the user cancels.
func (m *Machine) PickFolder(ctx context.Context) (string, error) {
	c, err := m.picker()
	if err != nil {
		return "", err
	}
	c.Env = m.ChildEnv()
	out, err := m.run.Run(ctx, c)
	if err != nil {
		// zenity and kdialog exit 1 on cancel and say nothing; with something on
		// stderr it is a failure. powershell and macScript exit 0 on cancel.
		var exit *ExitError
		if m.goos != "windows" && errors.As(err, &exit) && exit.Code == 1 && exit.Stderr == "" {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// picker is the command that shows the folder picker.
func (m *Machine) picker() (Cmd, error) {
	switch m.goos {
	case "darwin":
		var args []string
		for _, line := range macScript {
			args = append(args, "-e", line)
		}
		return Cmd{Name: "osascript", Args: args}, nil
	case "windows":
		return Cmd{Name: "powershell", Args: []string{"-NoProfile", "-STA", "-Command", windowsPicker}}, nil
	}
	if _, err := m.lookPath("zenity"); err == nil {
		return Cmd{Name: "zenity", Args: []string{"--file-selection", "--directory"}}, nil
	}
	if _, err := m.lookPath("kdialog"); err == nil {
		return Cmd{Name: "kdialog", Args: []string{"--getexistingdirectory"}}, nil
	}
	return Cmd{}, errors.New("no folder picker: neither zenity nor kdialog was found")
}
