package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/config"
	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

func TestMarkSession(t *testing.T) {
	st := home.State{Items: []home.Row{
		{Item: inbox.Item{ID: "q-1", Kind: inbox.KindQuestion}, Detail: []string{"asked 10:00"}},
		{Item: inbox.Item{ID: "o-2", Kind: inbox.KindOutgoing}},
		{Item: inbox.Item{ID: "pr-3", Kind: inbox.KindReview}, Detail: []string{"added 10:00"}},
		{Conv: &inbox.Conversation{ID: "c-4"}},
	}}
	want := map[string][]string{
		"q-1":  {"asked 10:00", "claude session not connected"},
		"o-2":  {"claude session not connected"},
		"pr-3": {"added 10:00"},
		"c-4":  nil,
	}
	got := markSession(st, false)
	for id, detail := range want {
		if row, _ := got.Row(id); !slices.Equal(row.Detail, detail) {
			t.Errorf("%s detail = %q, want %q", id, row.Detail, detail)
		}
	}
	for _, row := range markSession(st, true).Items {
		if slices.Contains(row.Detail, "claude session not connected") {
			t.Errorf("%s is marked while connected", row.ID())
		}
	}
	if row, _ := st.Row("q-1"); len(row.Detail) != 1 {
		t.Errorf("the input changed: %q", row.Detail)
	}
}

func TestBuildStateShowsAFailedPush(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	in := inbox.New(inbox.Options{DefaultBudget: 6})
	personas := persona.New(in, persona.Defaults(cfg.RoomChannelID, ""))
	if err := in.Add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion}); err != nil {
		t.Fatal(err)
	}
	const line = "push to claude failed · broken pipe"
	for failure, want := range map[string]bool{"broken pipe": true, "": false} {
		if err := in.SetPushed("q-1", failure); err != nil {
			t.Fatal(err)
		}
		st := buildState(cfg, in, personas, time.Now())
		if row, _ := st.Row("q-1"); slices.Contains(row.Detail, line) != want {
			t.Errorf("failure %q: detail = %q", failure, row.Detail)
		}
		b, err := json.Marshal(home.Render(st, time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), line) != want {
			t.Errorf("failure %q: view has the line = %v", failure, !want)
		}
	}
}

func TestBuildStateDropsAFailedPushOnceTheItemMovesOn(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	for name, moveOn := range map[string]func(*inbox.Inbox) error{
		"gets a draft": func(in *inbox.Inbox) error { return in.SetDraft("q-1", "an answer", "") },
		"resolves": func(in *inbox.Inbox) error {
			if err := in.Transition("q-1", inbox.StateRejected); err != nil {
				return err
			}
			return in.Transition("q-1", inbox.StateResolved)
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := inbox.New(inbox.Options{DefaultBudget: 6})
			personas := persona.New(in, persona.Defaults(cfg.RoomChannelID, ""))
			if err := in.Add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion}); err != nil {
				t.Fatal(err)
			}
			if err := in.SetPushed("q-1", "broken pipe"); err != nil {
				t.Fatal(err)
			}
			shown := func() bool {
				b, err := json.Marshal(home.Render(buildState(cfg, in, personas, time.Now()), time.Now()))
				if err != nil {
					t.Fatal(err)
				}
				return strings.Contains(string(b), "push to claude failed")
			}
			if !shown() {
				t.Fatal("the failure is not shown to begin with")
			}
			if err := moveOn(in); err != nil {
				t.Fatal(err)
			}
			if it, _ := in.Get("q-1"); it.PushError != "" {
				t.Errorf("PushError = %q", it.PushError)
			}
			if shown() {
				t.Error("the view still says the push failed")
			}
		})
	}
}

func TestBuildStateShowsAHeldDraftsPoster(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 1}
	in := inbox.New(inbox.Options{DefaultBudget: 1})
	personas := persona.New(in, persona.Defaults(cfg.RoomChannelID, ""))
	crumb := inbox.Persona{Name: "crumb", IconEmoji: ":bread:"}
	for _, text := range []string{"first", "held"} {
		if _, err := in.PostAs("c-1", text, "", crumb); err != nil {
			t.Fatal(err)
		}
	}
	row, ok := buildState(cfg, in, personas, time.Now()).Row("c-1")
	if !ok || row.Item.Persona != crumb {
		t.Fatalf("row = %+v (found %v), want persona %+v", row, ok, crumb)
	}
}

func TestRoomWiringShowsQuestionsAndTheMissingSession(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test")
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	rm := newRoom(cfg, api, svc, reviews, logger)
	if p, ok := svc.Poster.(kindPoster); !ok || p.room != rm || p.review != reviews {
		t.Fatalf("poster = %#v", svc.Poster)
	}
	if err := svc.Inbox.Add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion, From: "U0RILEY",
		Question: "why the loopback rule?", Sources: "a.go\nb.go"}); err != nil {
		t.Fatal(err)
	}

	row, ok := svc.State().Row("q-1")
	if !ok || row.From != "<@U0RILEY>" || row.Question != "why the loopback rule?" ||
		!slices.Equal(row.Sources, []string{"a.go", "b.go"}) {
		t.Fatalf("row = %+v (found %v)", row, ok)
	}
	b, err := json.Marshal(home.Render(svc.State(), time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"why the loopback rule?", "claude not plugged in yet"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("view lacks %q", want)
		}
	}
}

func TestRoomWiringRoutesByKind(t *testing.T) {
	var posts []string // thread_ts and text of each slack post
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat.postMessage") {
			posts = append(posts, r.FormValue("thread_ts")+" "+r.FormValue("text"))
		}
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C0ROOM","ts":"2.2"}`)
	}))
	defer srv.Close()

	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", ReviewChannelID: "C0PR", DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	newRoom(cfg, api, svc, reviews, logger)
	ctx := context.Background()

	// A review still goes to the review service, which knows no post for it.
	err = svc.Poster.Post(ctx, home.Post{Item: inbox.Item{ID: "pr-1", Kind: inbox.KindReview}})
	if err == nil || !strings.Contains(err.Error(), "pr post for pr-1") {
		t.Errorf("review post: %v", err)
	}

	// A question and a held conversation draft go to the room.
	question := inbox.Item{ID: "q-1", Kind: inbox.KindQuestion, Thread: "1.1"}
	if err := svc.Poster.Redraft(ctx, question, "shorter"); err == nil ||
		!strings.Contains(err.Error(), "claude session not connected") {
		t.Errorf("redraft: %v", err)
	}
	if err := svc.Poster.Stop(ctx, question); err != nil {
		t.Errorf("stop: %v", err)
	}
	if err := svc.Poster.Post(ctx, home.Post{ConvID: "1.0", Text: "held"}); err != nil {
		t.Errorf("held post: %v", err)
	}
	d, ok := svc.Poster.(home.Decliner)
	if !ok {
		t.Fatal("the poster declines nothing")
	}
	if err := d.Decline(ctx, question); err != nil {
		t.Errorf("decline: %v", err)
	}
	if want := []string{"1.0 held", "1.1 declined"}; !slices.Equal(posts, want) {
		t.Errorf("posts = %q, want %q", posts, want)
	}
}
