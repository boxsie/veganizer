package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeSide is a slack side that does nothing but say when it starts and stops.
type fakeSide struct {
	starts chan SlackSink // the sink of each run, as it starts
	stops  chan struct{}  // one for each run that has ended
}

func newFakeSide() *fakeSide {
	return &fakeSide{starts: make(chan SlackSink, 10), stops: make(chan struct{}, 10)}
}

func (f *fakeSide) run(ctx context.Context, sink SlackSink) error {
	f.starts <- sink
	<-ctx.Done()
	f.stops <- struct{}{}
	return ctx.Err()
}

// started waits for a run to start and returns its sink.
func (f *fakeSide) started(t *testing.T) SlackSink {
	t.Helper()
	select {
	case sink := <-f.starts:
		return sink
	case <-time.After(10 * time.Second):
		t.Fatal("the slack side didn't start")
		return nil
	}
}

func (f *fakeSide) stopped(t *testing.T) {
	t.Helper()
	select {
	case <-f.stops:
	case <-time.After(10 * time.Second):
		t.Fatal("the slack side didn't stop")
	}
}

// notStarted checks that no run starts for a while.
func (f *fakeSide) notStarted(t *testing.T) {
	t.Helper()
	select {
	case <-f.starts:
		t.Error("the slack side started")
	case <-time.After(200 * time.Millisecond):
	}
}

// slackSeat is a set-up seat with side as its slack side, its claude ready, and
// the sink the side was started with.
func slackSeat(t *testing.T) (*chatSeat, *fakeSide, SlackSink) {
	t.Helper()
	side := newFakeSide()
	c := chatSeatWith(t, loggedInClaude, "", side.run)
	sink := side.started(t)
	c.claudeIs(t, "ready")
	return c, side, sink
}

// lastStatus is the last status among frames. Claude's own can come at any time,
// so what slack said is looked for in the latest one.
func lastStatus(t *testing.T, frames []frame) map[string]any {
	t.Helper()
	statuses := ofKind(frames, KindStatus)
	if len(statuses) == 0 {
		t.Fatalf("no status in %q", kindsOf(frames))
	}
	return statuses[len(statuses)-1].data
}

// statusWhere reads up to the first status with want under key, and returns the
// events read.
func (c *chatSeat) statusWhere(t *testing.T, key string, want any) []frame {
	t.Helper()
	next := c.next(t)
	var frames []frame
	for {
		f := next() // fails the test if none comes
		frames = append(frames, f)
		if f.kind == KindStatus && reflect.DeepEqual(f.data[key], want) {
			return frames
		}
	}
}

func TestSlackDownAndBack(t *testing.T) {
	c, _, sink := slackSeat(t)
	since := time.Date(2026, 11, 27, 10, 2, 30, 0, time.Local)
	sink.SlackState(SlackState{Retries: 3, Since: since, Bot: "veganizer-morgan"})
	check := func(frames []frame) {
		t.Helper()
		if got := lastStatus(t, frames); got["slack"] != "no connection · retrying" {
			t.Errorf("status = %v", got)
		}
		card := frames[len(frames)-1].data
		if card["key"] != "no_slack" || card["retry"] != 3.0 || card["since"] != "10:02" ||
			card["title"] != "can't reach slack. trying again every few seconds." ||
			card["token"] != "" || card["link"] != "" {
			t.Errorf("trouble = %v", card)
		}
	}
	check(c.until(t, KindTrouble))

	// a page opened meanwhile is told too, after the history that would take the
	// card away
	c.frames = c.stream(t)
	opening := c.until(t, KindTrouble)
	if got := strings.Join(kindsOf(opening), " "); got != "status history trouble" {
		t.Errorf("the stream opens with %q", got)
	}
	check(opening)

	sink.SlackState(SlackState{Connected: true, Bot: "veganizer-morgan", Room: "our-claudes"})
	frames := c.statusWhere(t, "slack", "connected")
	up := lastStatus(t, frames)
	if up["slack_bot"] != "veganizer-morgan" || up["slack_room"] != "our-claudes" || up["claude"] != "ready" {
		t.Errorf("once back: %v", up)
	}
	if cards := ofKind(frames, KindTrouble); len(cards) != 0 {
		t.Errorf("a card once back: %v", cards)
	}

	// no card is left for a page opened now: none comes between the history and
	// what is said next
	c.frames = c.stream(t)
	c.until(t, KindHistory)
	sink.Offer(Teammate{State: TeammateOffer, User: "U0THEIRS"})
	offer := map[string]any{"state": "offer", "user": "U0THEIRS", "name": ""}
	frames = c.statusWhere(t, "teammate", offer)
	if cards := ofKind(frames, KindTrouble); len(cards) != 0 {
		t.Errorf("a page opened once back has %v", cards)
	}
}

// A switch of folders replaces the chat, and slack's card with it: it is sent
// again.
func TestSlackTroubleOutlastsAFolderSwitch(t *testing.T) {
	c, _, sink := slackSeat(t)
	sink.SlackState(SlackState{Retries: 1, Since: time.Now()})
	c.until(t, KindTrouble)
	c.machine.pick(t.TempDir())
	frames := c.switchTo(t, `{"choose":true}`)
	cards := ofKind(frames, KindTrouble)
	if len(cards) != 1 || cards[0].data["key"] != "no_slack" {
		t.Errorf("after the switch: %v", cards)
	}
}

func TestSlackTokenRefused(t *testing.T) {
	c, _, sink := slackSeat(t)
	for _, tc := range []struct{ token, appID, title, link string }{
		{"bot", "", "slack turned your bot token away.", ""},
		{"bot", "A0APP", "slack turned your bot token away.", "https://api.slack.com/apps/A0APP/general"},
		{"app", "A0APP", "slack turned your app token away.", "https://api.slack.com/apps/A0APP/general"},
		{"both", "", "slack turned both your tokens away.", ""},
	} {
		sink.SlackState(SlackState{Retries: 1, Since: time.Now(), Refused: tc.token, Said: "invalid_auth",
			AppID: tc.appID})
		frames := c.until(t, KindTrouble)
		if got := lastStatus(t, frames); got["slack"] != "token refused" {
			t.Errorf("%s: status = %v", tc.token, got)
		}
		card := frames[len(frames)-1].data
		if card["key"] != "token_refused" || card["token"] != tc.token || card["link"] != tc.link ||
			card["title"] != tc.title {
			t.Errorf("%s: trouble = %v", tc.token, card)
		}
	}
}

func TestAcceptTeammate(t *testing.T) {
	c, side, sink := slackSeat(t)
	seatJSON := func() map[string]any {
		t.Helper()
		var keys map[string]any
		if err := json.Unmarshal([]byte(readText(t, c.config)), &keys); err != nil {
			t.Fatal(err)
		}
		return keys
	}
	want := seatJSON()
	want["unknown"] = "kept"
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	writeSeat(t, c.config, string(data))
	accept := func(user string, status int) {
		t.Helper()
		c.post(t, "/api/teammate/accept", `{"user":"`+user+`"}`, status)
	}
	// says waits for a status with the teammate as given
	says := func(state, user, name string) {
		t.Helper()
		c.statusWhere(t, "teammate", map[string]any{"state": state, "user": user, "name": name})
	}

	// nothing is on offer yet
	accept("U0THEIRS", http.StatusConflict)
	accept("", http.StatusConflict)
	sink.Offer(Teammate{State: TeammateOffer, User: "U0THEIRS", Name: "veganizer-riley"})
	says("offer", "U0THEIRS", "veganizer-riley")
	accept("U0SOMEBODY", http.StatusConflict)
	if got := seatJSON(); !reflect.DeepEqual(got, want) {
		t.Errorf("a refusal changed seat.json: %v", got)
	}
	select {
	case <-side.stops:
		t.Error("a refusal stopped the slack side")
	default:
	}

	accept("U0THEIRS", http.StatusNoContent)
	says("added", "U0THEIRS", "veganizer-riley")
	want["other_bot_user_id"] = "U0THEIRS"
	if got := seatJSON(); !reflect.DeepEqual(got, want) {
		t.Errorf("seat.json = %v, want %v", got, want)
	}
	side.stopped(t)
	again := side.started(t)
	// the new run knows the id only: the name stays
	again.Offer(Teammate{State: TeammateAdded, User: "U0THEIRS"})
	says("added", "U0THEIRS", "veganizer-riley")
	accept("U0THEIRS", http.StatusConflict)
}

// The slack side waits for the seat to be set up, starts with the save, and is
// over before Run returns.
func TestSlackStartsAfterSetup(t *testing.T) {
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	side := newFakeSide()
	opened, stop := seatUp(t, Options{
		StateDir:   t.TempDir(),
		ConfigPath: filepath.Join(t.TempDir(), "seat.json"),
		SlackAPI:   newFakeSlack(t).url,
		Machine:    &fakeMachine{},
		Folders:    func() []string { return []string{"/code/web"} },
		Slack:      side.run,
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	res, err := client.Get(opened) // takes the cookie
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	base, _, _ := strings.Cut(opened, "/?")
	side.notStarted(t)

	request := func(method, path, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d", method, path, res.StatusCode)
		}
	}
	request(http.MethodPost, "/api/setup/token", `{"kind":"bot","token":"`+testBot+`"}`)
	request(http.MethodPost, "/api/setup/token", `{"kind":"app","token":"`+testApp+`"}`)
	request(http.MethodPost, "/api/setup/pick", `{"owner":"U0OWNER","room":"C0ROOM"}`)
	request(http.MethodGet, "/api/setup/project", "")
	request(http.MethodPost, "/api/setup/folder", `{"dir":"/code/web"}`)
	side.notStarted(t)
	request(http.MethodPost, "/api/setup/save", `{}`)
	side.started(t)

	// another save starts it again
	request(http.MethodPost, "/api/setup/save", `{}`)
	side.stopped(t)
	side.started(t)

	stop()
	select {
	case <-side.stops:
	default:
		t.Error("Run returned ahead of the slack side")
	}
}

// A run that ends by itself isn't started again until something asks.
func TestSlackSideThatFailsWaits(t *testing.T) {
	s := setUpDone(&server{kick: make(chan struct{}, 1)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	starts := make(chan SlackSink, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runSlack(ctx, func(_ context.Context, sink SlackSink) error {
			starts <- sink
			return errors.New("no seat.json")
		}, nil)
	}()
	side := &fakeSide{starts: starts}
	side.started(t)
	side.notStarted(t)
	s.kickSlack()
	side.started(t)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runSlack didn't return")
	}
}
