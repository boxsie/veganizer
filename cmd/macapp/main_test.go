package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	exe, out := filepath.Join(dir, "veganizer"), filepath.Join(dir, "veganizer-mac.zip")
	if err := os.WriteFile(exe, []byte("fake binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	if code := run([]string{"-exe", exe, "-version", "1a2b3c4", "-out", out}, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	z, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	var names []string
	for _, f := range z.File {
		names = append(names, f.Name)
	}
	for _, name := range []string{"veganizer.app/Contents/Info.plist", "veganizer.app/Contents/MacOS/veganizer"} {
		if !slices.Contains(names, name) {
			t.Errorf("the zip lacks %s: %q", name, names)
		}
	}
}

func TestRunFails(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "veganizer-mac.zip")
	for name, tc := range map[string]struct {
		args []string
		code int
	}{
		"no flags":   {nil, 2},
		"no version": {[]string{"-exe", "x", "-out", out}, 2},
		"no binary":  {[]string{"-exe", filepath.Join(dir, "gone"), "-version", "v", "-out", out}, 1},
	} {
		var stderr strings.Builder
		if code := run(tc.args, &stderr); code != tc.code || stderr.Len() == 0 {
			t.Errorf("%s: exit %d, stderr %q", name, code, &stderr)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: wrote %s", name, out)
		}
	}
}
