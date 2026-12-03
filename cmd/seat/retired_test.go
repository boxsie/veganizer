package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// moduleRoot is the module's folder, seen from this package's.
var moduleRoot = filepath.Join("..", "..")

// The terminal path is retired: nothing imports the bridge, which carried it, or
// names the capability claude's channel pushes needed.
func TestNoBridgeAndNoChannelCapability(t *testing.T) {
	// in two parts, so that this file doesn't hold what it looks for
	bridge := "veganizer/internal/" + "bridge"
	capability := "claude/" + "channel"

	seen := 0
	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen++
		if strings.Contains(string(src), capability) {
			t.Errorf("%s names %s", path, capability)
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if imported == bridge {
				t.Errorf("%s imports %s", path, bridge)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// a walk from the wrong folder would pass by finding nothing
	if _, err := os.Stat(filepath.Join(moduleRoot, "go.mod")); err != nil || seen == 0 {
		t.Fatalf("read %d go files under %s: %v", seen, moduleRoot, err)
	}
}

// The room's claude may read only inside the room folder, and the setup guide
// says so.
func TestSetupGuideRoomReadsStayInTheFolder(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join(moduleRoot, "docs", "setup.md"))
	if err != nil {
		t.Fatal(err)
	}
	// so that a line break between two words hides nothing
	text := strings.Join(strings.Fields(string(doc)), " ")
	if gone := "doesn't confine"; strings.Contains(text, gone) {
		t.Errorf("docs/setup.md says %q", gone)
	}
	// so that dropping the sentence doesn't pass
	if want := "outside it is refused"; !strings.Contains(text, want) {
		t.Errorf("docs/setup.md doesn't say a read %s", want)
	}
}

// The setup guide is the app's: it says nothing of the terminal path.
func TestSetupGuideLeavesOutTheTerminalPath(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join(moduleRoot, "docs", "setup.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{
		"seat channel",
		".mcp.json",
		"--dangerously-load-development-channels",
		"channelsEnabled",
		"vgz-smoke",
	} {
		if strings.Contains(string(doc), gone) {
			t.Errorf("docs/setup.md mentions %q", gone)
		}
	}
	const account = "claude code logged in with a claude.ai account or a console api key"
	if !strings.Contains(string(doc), account) {
		t.Errorf("docs/setup.md lacks the account line %q", account)
	}
}
