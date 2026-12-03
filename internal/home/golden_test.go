package home

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func readGolden(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func normalise(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// diffJSON fails with the first differing line of the two indented documents.
func diffJSON(t *testing.T, got, want any) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	pretty := func(v any) []string {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(string(b), "\n")
	}
	g, w := pretty(got), pretty(want)
	i := 0
	for i < len(g) && i < len(w) && g[i] == w[i] {
		i++
	}
	around := func(lines []string) string {
		return strings.Join(lines[max(i-6, 0):min(i+6, len(lines))], "\n")
	}
	t.Fatalf("differs at line %d\n--- got\n%s\n--- want\n%s", i+1, around(g), around(w))
}

func TestGoldenHomeFrames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  State
		now    time.Time
		blocks int
	}{
		{"1-empty", emptyState(), clockAt(14, 2), 11},
		{"2-busy", busyState(), clockAt(14, 31), 37},
		{"3-mid-draft", midDraftState(), clockAt(14, 31), 14},
		{"4-budget-hit", budgetHitState(), clockAt(14, 41), 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := Render(tc.state, tc.now)
			if got := len(view.Blocks.BlockSet); got != tc.blocks {
				t.Errorf("%d blocks, want %d", got, tc.blocks)
			}
			if view.Type != "home" {
				t.Errorf("type = %q", view.Type)
			}
			want := readGolden(t, tc.name)["blocks"]
			if n := len(want.([]any)); n != tc.blocks {
				t.Errorf("golden has %d blocks, want %d", n, tc.blocks)
			}
			diffJSON(t, normalise(t, view.Blocks), want)
		})
	}
}

func TestGoldenEditModal(t *testing.T) {
	modal := EditModal(q41())
	if got := len(modal.Blocks.BlockSet); got != 7 {
		t.Errorf("%d blocks, want 7", got)
	}
	if want := `{"item": "q-41", "hash": "v3"}`; modal.PrivateMetadata != want {
		t.Errorf("private_metadata = %q, want %q", modal.PrivateMetadata, want)
	}
	if modal.CallbackID != "edit_draft" {
		t.Errorf("callback_id = %q", modal.CallbackID)
	}
	diffJSON(t, normalise(t, modal), any(readGolden(t, "5-edit-modal")))
}
