package main

import (
	"context"
	"encoding/json"
	"errors"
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
	"veganizer/internal/review"
	"veganizer/internal/slackx"
)

func TestNewHomeWiresReviews(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", ReviewChannelID: "C0PR",
		StateDir: t.TempDir(), DefaultBudget: 1, ReviewTimeout: "2m"}
	svc, rv, err := newHome(cfg, slack.New("xoxb-test"), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if rv.Inbox != svc.Inbox || rv.Personas != svc.Personas || rv.API == nil ||
		rv.OwnerID != "U0OWNER" || rv.ChannelID != "C0PR" || rv.Timeout != 2*time.Minute ||
		rv.Changed == nil || rv.Save == nil {
		t.Fatalf("reviews = %+v", rv)
	}
	if _, ok := rv.Runner.(review.OSRunner); !ok {
		t.Errorf("runner = %T", rv.Runner)
	}
	if p, ok := svc.Poster.(kindPoster); !ok || p.review != home.Poster(rv) {
		t.Fatalf("poster = %#v", svc.Poster)
	}

	// A review item reaches the review service, which knows no post for it.
	ctx := context.Background()
	err = svc.Poster.Post(ctx, home.Post{Item: inbox.Item{ID: "pr-1", Kind: inbox.KindReview}})
	if err == nil || !strings.Contains(err.Error(), "pr post for pr-1") {
		t.Errorf("review post: %v", err)
	}
	if err := svc.Poster.Stop(ctx, inbox.Item{ID: "pr-1", Kind: inbox.KindReview}); err != nil {
		t.Errorf("review stop: %v", err)
	}
	// Anything else, a held conversation draft included, is refused.
	for _, it := range []inbox.Item{{}, {ID: "q-1", Kind: inbox.KindQuestion}, {ID: "o-1", Kind: inbox.KindOutgoing}} {
		for what, err := range map[string]error{
			"post":    svc.Poster.Post(ctx, home.Post{Item: it}),
			"redraft": svc.Poster.Redraft(ctx, it, "note"),
			"stop":    svc.Poster.Stop(ctx, it),
		} {
			if !errors.Is(err, errNotWired) {
				t.Errorf("%s %q: %v", what, it.Kind, err)
			}
		}
	}

	// A failed review's note shows on its row.
	if err := svc.Inbox.Add(inbox.Item{ID: "pr-2", Kind: inbox.KindReview}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Inbox.SetDraft("pr-2", "", "review failed: gh not found on PATH"); err != nil {
		t.Fatal(err)
	}
	row, ok := buildState(cfg, svc.Inbox, svc.Personas, time.Now()).Row("pr-2")
	if !ok || !slices.Contains(row.Detail, "review failed: gh not found on PATH") {
		t.Errorf("row = %+v (found %v)", row, ok)
	}
}

var (
	_ slackx.Handler = (*home.Service)(nil)
	_ slackx.Handler = (*review.Service)(nil)
	_ slackx.Handler = handlers(nil)
	_ home.Poster    = kindPoster{}
)

func TestNewHomeShowsTheInbox(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", ReviewChannelID: "C0PR",
		StateDir: t.TempDir(), DefaultBudget: 1}
	svc, _, err := newHome(cfg, slack.New("xoxb-test"), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if svc.Publisher.UserID != "U0OWNER" || svc.Publisher.Render == nil || svc.Save == nil {
		t.Fatalf("service = %+v", svc)
	}

	for _, it := range []inbox.Item{
		{ID: "q-1", Kind: inbox.KindQuestion},
		{ID: "pr-2", Kind: inbox.KindReview},
		{ID: "o-3", Kind: inbox.KindOutgoing, Draft: "an ask"},
	} {
		if err := svc.Inbox.Add(it); err != nil {
			t.Fatal(err)
		}
	}
	// A budget-hit conversation that no item points at still shows.
	for _, text := range []string{"first", "held"} {
		if _, err := svc.Inbox.Post("c-9", text); err != nil {
			t.Fatal(err)
		}
	}

	st := buildState(cfg, svc.Inbox, svc.Personas, time.Now())
	for id, name := range map[string]string{"q-1": "biscuit", "pr-2": "nitpick", "o-3": "biscuit", "c-9": "biscuit"} {
		row, ok := st.Row(id)
		if !ok || row.Item.Persona.Name != name {
			t.Errorf("row %s = %+v (found %v), want persona %s", id, row, ok, name)
		}
	}
	view := home.Render(svc.State(), time.Now())
	b, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"act:q-1", "act:pr-2", "act:o-3", "act:c-9", "an ask", "held"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("view lacks %q", want)
		}
	}
}

func TestNewHomeAsksSlackForNamesAndChannels(t *testing.T) {
	userCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/auth.test":
			body = `{"ok":true,"url":"https://work.slack.com/","user":"morgan-claude","user_id":"U0BOT"}`
		case "/users.info":
			// The first lookup fails, so the next call has to ask again.
			if userCalls++; userCalls == 1 {
				body = `{"ok":false,"error":"ratelimited"}`
			} else {
				body = `{"ok":true,"user":{"id":"U0OWNER","name":"morgan.m","profile":{"display_name":"morgan"}}}`
			}
		case "/users.conversations":
			if types := r.FormValue("types"); types != "public_channel,private_channel" {
				t.Errorf("types = %q", types)
			}
			if r.FormValue("cursor") == "" {
				body = `{"ok":true,"channels":[{"id":"C0ROOM","name":"veganizer"}],"response_metadata":{"next_cursor":"p2"}}`
			} else {
				body = `{"ok":true,"channels":[{"id":"C0PR","name":"pr-reviews"}],"response_metadata":{"next_cursor":""}}`
			}
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", ReviewChannelID: "C0PR"}
	api := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))
	svc, _, err := newHome(cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	svc.Identify(ctx)
	if svc.BotUserID != "U0BOT" || svc.Settings.Owner != "U0OWNER" || svc.Settings.BotHandle != "morgan-claude" {
		t.Fatalf("after a failed users.info: bot %q, owner %q, handle %q",
			svc.BotUserID, svc.Settings.Owner, svc.Settings.BotHandle)
	}
	svc.Identify(ctx)
	svc.Identify(ctx)
	if svc.Settings.Owner != "morgan" || userCalls != 2 {
		t.Fatalf("owner %q after %d users.info calls", svc.Settings.Owner, userCalls)
	}

	channels, err := svc.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []persona.ChannelRef{
		{ID: "C0ROOM", Name: "veganizer", URL: "https://work.slack.com/archives/C0ROOM"},
		{ID: "C0PR", Name: "pr-reviews", URL: "https://work.slack.com/archives/C0PR"},
	}
	if !slices.Equal(channels, want) {
		t.Fatalf("channels = %+v", channels)
	}

	svc.Settings.SetChannels(channels)
	b, err := json.Marshal(svc.Settings.View())
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"morgan's claude · per channel", "the room", "pr reviews · 👀 or @-mention", "your teammate sees"} {
		if !strings.Contains(string(b), text) {
			t.Errorf("settings lack %q", text)
		}
	}
}
