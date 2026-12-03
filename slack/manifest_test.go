package slackapp

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cmd/site's tests read the same table.
func TestName(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "names.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		First string `json:"first"`
		Want  string `json:"want"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	empty, longest := false, 0
	for _, c := range cases {
		got := Name(c.First)
		if got != c.Want {
			t.Errorf("Name(%q) = %q, want %q", c.First, got, c.Want)
		}
		if len(got) > 35 {
			t.Errorf("Name(%q) is %d characters", c.First, len(got))
		}
		empty = empty || c.First == "" && c.Want == ""
		longest = max(longest, len(c.Want))
	}
	if !empty || longest != 35 {
		t.Errorf("the table lacks the empty name (%v) or a name of 35 (longest %d)", !empty, longest)
	}
}

// An accent typed as a mark of its own is dropped, as it is from a whole letter.
func TestNameDecomposed(t *testing.T) {
	first := "Jose" + string(rune(0x301))
	if got := Name(first); got != "veganizer-jose" {
		t.Errorf("Name(%q) = %q", first, got)
	}
}

func TestRename(t *testing.T) {
	if got := Rename(Manifest, Name("")); got != Manifest {
		t.Errorf("an empty name changed the manifest:\n%s", got)
	}
	for _, line := range []string{"\n  name: veganizer seat\n", "\n    display_name: veganizer\n"} {
		if !strings.Contains(Manifest, line) {
			t.Fatalf("the manifest lacks %q", line)
		}
	}

	before := strings.Split(Manifest, "\n")
	after := strings.Split(Rename(Manifest, "veganizer-morgan"), "\n")
	if len(before) != len(after) {
		t.Fatalf("%d lines became %d", len(before), len(after))
	}
	var changed []string
	for i, line := range after {
		if line != before[i] {
			changed = append(changed, line)
		}
	}
	if want := []string{"  name: veganizer-morgan", "    display_name: veganizer-morgan"}; !slices.Equal(changed, want) {
		t.Errorf("changed lines = %q, want %q", changed, want)
	}
}

func TestNewAppURL(t *testing.T) {
	manifest := Rename(Manifest, "veganizer-morgan")
	link, err := url.Parse(NewAppURL(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if link.Scheme != "https" || link.Host != "api.slack.com" || link.Path != "/apps" {
		t.Errorf("link goes to %s://%s%s", link.Scheme, link.Host, link.Path)
	}
	query, err := url.ParseQuery(link.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if query.Get("new_app") != "1" || query.Get("manifest_yaml") != manifest {
		t.Errorf("query = %q", query)
	}
	if strings.Contains(link.RawQuery, "+") {
		t.Error("the link has a +; spaces are %20")
	}
}
