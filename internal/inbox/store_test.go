package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	in, err := Open(dir, Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Add(Item{ID: "q-41", Kind: KindQuestion, Conversation: "c-9", Draft: "a draft", Note: "a note"}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	if err := in.Add(Item{ID: "pr-412", Kind: KindReview, Conversation: "c-3", Draft: "lgtm", Note: "n"}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	if err := in.Add(Item{ID: "o-17", Kind: KindOutgoing, Conversation: "c-9"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []State{StateRejected, StateResolved} {
		if err := in.Transition("q-41", s); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Minute)
	}
	if it, _ := in.Get("q-41"); it.ResolvedAt.IsZero() {
		t.Fatal("ResolvedAt not set")
	}
	for range 7 {
		if _, err := in.Post("c-9", "held text"); err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := in.Conversation("c-9"); !c.HasHeld || c.Held != "held text" {
		t.Fatalf("no held draft: %+v", c)
	}
	in.SetChannel("C1", Channel{Name: "morgan", Icon: ":cow:", Suffix: "-m", Personality: "terse"})
	in.SetChannel("C2", Channel{Name: "riley", Icon: ":seedling:", Suffix: "-r", Personality: "warm"})
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}

	back, err := Open(dir, Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in.items, back.items) {
		t.Fatalf("items differ:\n%+v\n%+v", in.items, back.items)
	}
	if !reflect.DeepEqual(in.convs, back.convs) {
		t.Fatalf("conversations differ:\n%+v\n%+v", in.convs, back.convs)
	}
	if !reflect.DeepEqual(in.Channels(), back.Channels()) || len(back.Channels()) != 2 {
		t.Fatalf("channels differ: %+v vs %+v", in.Channels(), back.Channels())
	}
}

func TestPushRecordAndHeldDraftSurviveSaveLoad(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	in, err := Open(dir, Options{Clock: clk, DefaultBudget: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"q-1", "q-2"} {
		if err := in.Add(Item{ID: id, Kind: KindQuestion, Conversation: "c-1"}); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(time.Minute)
	before, _ := in.Get("q-1")
	if err := in.SetPushed("q-1", ""); err != nil {
		t.Fatal(err)
	}
	if err := in.SetPushed("q-2", "broken pipe"); err != nil {
		t.Fatal(err)
	}
	pushed, _ := in.Get("q-1")
	want := before
	want.Pushed = true
	if pushed != want {
		t.Fatalf("SetPushed changed more than the flag: %+v -> %+v", before, pushed)
	}
	failed, _ := in.Get("q-2")
	if failed.Pushed || failed.PushError != "broken pipe" || failed.Version != 1 ||
		!failed.UpdatedAt.Equal(failed.CreatedAt) {
		t.Fatalf("failed push = %+v", failed)
	}
	if err := in.SetPushed("q-9", ""); err == nil {
		t.Fatal("SetPushed on an unknown item did not error")
	}

	p := Persona{Name: "crumb", IconEmoji: ":bread:"}
	for _, text := range []string{"first", "held"} {
		if _, err := in.PostAs("c-1", text, "q-2", p); err != nil {
			t.Fatal(err)
		}
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(dir, Options{Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	if it, _ := back.Get("q-1"); !it.Pushed || it.PushError != "" {
		t.Errorf("loaded q-1 = %+v", it)
	}
	if it, _ := back.Get("q-2"); it.Pushed || it.PushError != "broken pipe" {
		t.Errorf("loaded q-2 = %+v", it)
	}
	if c, _ := back.Conversation("c-1"); c.Held != "held" || c.HeldItem != "q-2" || c.HeldPersona != p {
		t.Errorf("loaded conversation = %+v", c)
	}

	// A later push that works clears the failure.
	if err := back.SetPushed("q-2", ""); err != nil {
		t.Fatal(err)
	}
	if it, _ := back.Get("q-2"); !it.Pushed || it.PushError != "" {
		t.Errorf("after a good push: %+v", it)
	}
}

func TestOpenCorruptFile(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock()
	in, _ := Open(dir, Options{Clock: clk})
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion}); err != nil {
		t.Fatal(err)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b[:len(b)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	back, err := Open(dir, Options{Clock: clk})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, ok := back.Get("q-1"); ok || len(back.Channels()) != 0 {
		t.Fatal("want empty inbox")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("inbox.json should be gone: %v", err)
	}
	bad, _ := filepath.Glob(filepath.Join(dir, "inbox.json.bad-*"))
	if len(bad) != 1 {
		t.Fatalf("bad files = %v", bad)
	}
}

func TestSaveUsesTempFileInSameDir(t *testing.T) {
	dir := t.TempDir()
	in, _ := Open(dir, Options{Clock: newFakeClock()})
	var seenOld, seenNew string
	in.rename = func(oldpath, newpath string) error {
		seenOld, seenNew = oldpath, newpath
		if _, err := os.Stat(oldpath); err != nil {
			t.Errorf("temp file missing at rename: %v", err)
		}
		return os.Rename(oldpath, newpath)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(dir, FileName)
	if filepath.Dir(seenOld) != dir || seenOld == final || seenNew != final {
		t.Fatalf("rename(%q, %q)", seenOld, seenNew)
	}
	if !strings.HasPrefix(filepath.Base(seenOld), "inbox.json.tmp-") {
		t.Fatalf("temp name %q", seenOld)
	}
	tmps, _ := filepath.Glob(filepath.Join(dir, "inbox.json.tmp-*"))
	if len(tmps) != 0 {
		t.Fatalf("leftover temp files: %v", tmps)
	}
	if _, err := os.Stat(final); err != nil {
		t.Fatal(err)
	}
}
