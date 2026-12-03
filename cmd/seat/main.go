// Command seat is the per-person app (bare `seat`, in the browser) and its
// headless daemon (`seat run`).
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/app"
	"veganizer/internal/config"
	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/onboard"
	"veganizer/internal/persona"
	"veganizer/internal/review"
	"veganizer/internal/room"
	"veganizer/internal/slackx"
)

// version is what `seat version` prints. A release build sets it with
// -ldflags "-X main.version=…" (scripts/build.sh).
var version = "dev"

func usage() {
	fmt.Fprintln(os.Stderr, "usage: seat  (the app, in your browser)\n       seat -demo  (the chat with a canned feed)\n       seat run [-config <path>]\n       seat install|version")
}

// commands are the subcommands that print where they were run from.
var commands = map[string]func(args []string) int{
	"-demo":   func([]string) int { return runDemo(context.Background()) },
	"run":     run,
	"channel": retired,
	"setup":   retired,
	"install": runInstall,
	"version": runVersion,
}

// served is `seat app --serve`. Tests replace it.
var served = runServed

func main() {
	os.Exit(dispatch(os.Args[1:], attachConsole, commands,
		func() int { return bareApp(runtime.GOOS)(context.Background()) }))
}

// dispatch runs what args ask for and returns the exit code: bare for none, one
// of cmds, after attach, or the hidden `app --serve`. The app, bare or served,
// attaches to no console.
func dispatch(args []string, attach func(), cmds map[string]func([]string) int, bare func() int) int {
	if len(args) == 0 {
		return bare()
	}
	if slices.Equal(args, []string{"app", "--serve"}) {
		return served(context.Background())
	}
	if cmd, ok := cmds[args[0]]; ok {
		attach()
		return cmd(args[1:])
	}
	usage()
	return 2
}

// retired is the commands of the terminal path, which the app replaced. They say
// so and do nothing else.
func retired([]string) int {
	fmt.Fprintln(os.Stderr, "veganizer is an app now: double-click it")
	return 2
}

// runVersion is `seat version`.
func runVersion([]string) int {
	fmt.Println(version)
	return 0
}

// loadConfig reads the file named by the -config flag in args. A nil config
// comes with the exit code; the reason has been written to stderr.
func loadConfig(command string, args []string, logger *log.Logger) (*config.Config, int) {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	defPath, err := config.DefaultPath()
	if err != nil {
		logger.Printf("%v", err)
		defPath = ""
	}
	path := fs.String("config", defPath, "path to seat.json")
	if err := fs.Parse(args); err != nil {
		return nil, 2
	}
	if *path == "" {
		usage()
		return nil, 2
	}

	cfg, err := config.Load(*path)
	if err != nil {
		logger.Printf("%v", err)
		return nil, 1
	}
	return cfg, 0
}

// run is `seat run`: the seat's slack side with no page and no claude.
func run(args []string) int {
	logger := log.New(os.Stderr, "seat: ", log.LstdFlags)

	cfg, code := loadConfig("run", args, logger)
	if cfg == nil {
		return code
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := startSeat(ctx, cfg, logger, nil)
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Printf("%v", err)
		return 1
	}
	return 0
}

// slackAPI is slack's web api; empty is the real one. Tests set it.
var slackAPI string

// startSeat is the seat's slack side: the inbox, the home tab, the room and pr
// reviews over socket mode, until ctx is done. `seat run` and the app both start
// it. sink hears how the connection is and of the teammate's bot; with a nil one
// that only goes to the log. A sink with a claude for the room, the app's, gets
// the room's questions to it.
func startSeat(ctx context.Context, cfg *config.Config, logger *log.Logger, sink app.SlackSink) error {
	var options []slack.Option
	if slackAPI != "" {
		options = append(options, slack.OptionAPIURL(slackAPI))
	}
	api := slack.New(cfg.BotToken, options...)
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		return err
	}
	for _, name := range []string{"gh", "claude"} {
		if _, err := reviews.Runner.LookPath(name); err != nil {
			logger.Printf("warning: %s not found on PATH: pr reviews will fail", name)
		}
	}
	rm := newRoom(cfg, api, svc, reviews, logger)

	if sink == nil {
		sink = logSink{logger}
	}
	watch := &teammateWatch{cfg: cfg, api: api, sink: sink, log: logger}
	// a seat started again must not hear from this one's lookup
	var lookup sync.WaitGroup
	defer lookup.Wait()
	if cfg.OtherBotUserID != "" {
		sink.Offer(app.Teammate{State: app.TeammateAdded, User: cfg.OtherBotUserID})
	} else {
		// a bot already in the room never joins it. beside the connection, which a
		// slow slack mustn't hold up
		lookup.Go(func() { watch.offerInRoom(ctx) })
	}
	report := &slackReport{ctx: ctx, cfg: cfg, api: api, sink: sink, log: logger}
	clicked, unplug := wireRoom(sink, cfg, svc, rm)
	defer unplug()
	defer stopReviews(svc.Inbox, reviews, logger)
	return slackx.Run(ctx, slackx.Options{
		BotToken: cfg.BotToken,
		AppToken: cfg.AppToken,
		APIURL:   slackAPI,
		Handler:  handlers{svc, reviews, rm, watch, clicked},
		Logger:   logger,
		OnState:  report.state,
	})
}

// wireRoom gives rm the claude its questions go to: the room's claude of sink, if
// sink has one. Otherwise nothing takes them and rm holds them. It returns what
// is to handle slack's events after the rest, and the unplug for when this seat
// stops. Call it before rm handles anything.
func wireRoom(sink app.SlackSink, cfg *config.Config, svc *home.Service, rm *room.Room) (afterClick, func()) {
	claudes, ok := sink.(app.RoomSink)
	if !ok {
		rm.Bridge = notPlugged{}
		return func() {}, func() {}
	}
	// claude can be back before Bridge is set, and what follows reads it: a push,
	// and the home tab's publish
	wired := make(chan struct{})
	changed := rm.Changed
	rm.Changed = func() {
		select {
		case <-wired:
		default:
			return // the publish below covers it
		}
		if changed != nil {
			changed()
		}
		claudes.RoomChanged()
	}
	pusher, unplug := claudes.PlugRoom(app.RoomLink{
		Call: rm.Call,
		OnConnect: func() {
			<-wired
			rm.OnConnect()
		},
		Lost:  rm.PushLost,
		Draft: func(item string) (app.Draft, bool) { return roomDraft(cfg, svc.Inbox, item) },
		View:  func() app.RoomView { return roomView(cfg, rm) },
	})
	rm.Bridge = pusher
	close(wired)
	// what an earlier run held goes in now; with claude away it waits for its return
	if rm.Connected() {
		rm.OnConnect()
	} else {
		rm.Changed()
	}
	// a click on the home tab can send an ask, or end one, without a word to rm
	return claudes.RoomChanged, unplug
}

// roomDraft is the draft of the item id, as the app's card shows it; false is
// none.
func roomDraft(cfg *config.Config, in *inbox.Inbox, id string) (app.Draft, bool) {
	it, ok := in.Get(id)
	if !ok || it.Draft == "" {
		return app.Draft{}, false
	}
	return app.Draft{Item: it.ID, Persona: it.Persona.Name, Text: it.Draft, Turn: turnOf(cfg, in, it)}, true
}

// roomView is the app's rows about the room: what is held for claude, and the
// asks the other claude has yet to answer.
func roomView(cfg *config.Config, rm *room.Room) app.RoomView {
	const theirClaude = teammate + "'s claude"
	row := func(it inbox.Item, who, text string) app.RoomRow {
		return app.RoomRow{Item: it.ID, Who: who, Text: text, Turn: turnOf(cfg, rm.Inbox, it)}
	}
	var view app.RoomView
	for _, it := range rm.Held() {
		who := cmp.Or(it.From, teammate)
		// the answer to an ask has no asker: it is the other claude's
		if it.Kind == inbox.KindOutgoing || it.From == cfg.OtherBotUserID && it.From != "" {
			who = theirClaude
		}
		view.Held = append(view.Held, row(it, who, it.Question))
	}
	for _, it := range rm.Inbox.Open() {
		if it.Kind == inbox.KindOutgoing && it.State == inbox.StateWaiting {
			view.InFlight = append(view.InFlight, row(it, theirClaude, it.Draft))
		}
	}
	return view
}

// turnOf is how far into its turn budget the conversation of it is.
func turnOf(cfg *config.Config, in *inbox.Inbox, it inbox.Item) app.Turn {
	turn := app.Turn{Of: cmp.Or(cfg.DefaultBudget, inbox.DefaultBudget)}
	if c, ok := in.Conversation(it.Conversation); ok {
		turn.N, turn.Of = c.Turns, c.Budget
	}
	return turn
}

// afterClick is a slackx.Handler that calls itself once a click on the home tab
// has been dealt with by the handlers ahead of it.
type afterClick func()

// EventsAPI does nothing: it is only about clicks.
func (afterClick) EventsAPI(context.Context, slackevents.EventsAPIEvent) {}

// Interactive calls f.
func (f afterClick) Interactive(context.Context, slack.InteractionCallback) { f() }

// stopReviews ends the reviews still running and waits for them. The app can
// start a seat again in the same process, and one that outlived its seat would
// save that seat's inbox over the next one's.
func stopReviews(in *inbox.Inbox, reviews *review.Service, logger *log.Logger) {
	for _, it := range in.Open() {
		if it.Kind != inbox.KindReview {
			continue
		}
		if err := reviews.Stop(context.Background(), it); err != nil {
			logger.Printf("review: stop %s: %v", it.ID, err)
		}
	}
}

// notPlugged stands in for the room's claude in a seat that has none, `seat run`.
// It is never connected, so the room holds its questions.
type notPlugged struct{}

func (notPlugged) Connected() bool { return false }

func (notPlugged) Push(string, map[string]string) error { return errors.New(notPluggedIn) }

// heldLine is what a row waiting on p says.
func heldLine(p room.Pusher) string {
	if _, ok := p.(notPlugged); ok {
		return notPluggedIn
	}
	return noSession
}

// logSink is the sink of a seat with no page.
type logSink struct{ log *log.Logger }

func (s logSink) SlackState(st app.SlackState) {
	switch {
	case st.Connected:
		s.log.Printf("slack: connected as @%s in #%s", st.Bot, st.Room)
	case st.Refused != "":
		s.log.Printf("slack: %s token refused (%s)", st.Refused, st.Said)
	default:
		s.log.Printf("slack: no connection, retry %d", st.Retries)
	}
}

func (s logSink) Offer(t app.Teammate) {
	s.log.Printf("slack: teammate's bot %s: %s", t.User, t.State)
}

// lookupTimeout is how long slack has to answer what a report or an offer asks of
// it. Provisional: it hasn't been timed against the real slack.
const lookupTimeout = 10 * time.Second

// slackReport tells the sink how the connection is, with the room's name and the
// app's id. slackx calls it one report at a time.
type slackReport struct {
	ctx  context.Context
	cfg  *config.Config
	api  *slack.Client
	sink app.SlackSink
	log  *log.Logger

	room, appID string // empty until slack has said
}

func (r *slackReport) state(st slackx.State) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	if st.Connected && r.room == "" {
		c, err := r.api.GetConversationInfoContext(ctx,
			&slack.GetConversationInfoInput{ChannelID: r.cfg.RoomChannelID})
		if err != nil {
			r.log.Printf("conversations.info %s: %v", r.cfg.RoomChannelID, err)
		} else {
			r.room = c.Name
		}
	}
	r.appID = cmp.Or(st.AppID, r.appID)
	// before any hello, bots.info is who knows the app
	if r.appID == "" && st.BotID != "" {
		id, _, err := onboard.Slack{APIURL: slackAPI}.AppID(ctx, r.api, st.BotID)
		if err != nil {
			r.log.Printf("%v", err)
		}
		r.appID = id
	}
	r.sink.SlackState(app.SlackState{
		Connected: st.Connected,
		Bot:       st.BotUser,
		Room:      r.room,
		Retries:   st.Retries,
		Since:     st.Since,
		Refused:   st.Refused,
		Said:      st.Said,
		TeamID:    st.TeamID,
		AppID:     r.appID,
	})
}

// teammateWatch offers the sink another bot in the room while seat.json names no
// teammate's bot: one that joins, and one already there as the seat starts. It is
// a slackx.Handler.
type teammateWatch struct {
	cfg  *config.Config
	api  *slack.Client
	sink app.SlackSink
	log  *log.Logger

	mu   sync.Mutex // guards self: the start's lookup and the events both ask
	self string     // our bot's user id, asked of slack once
}

// EventsAPI offers the one who joined, if that is another bot in the room.
func (w *teammateWatch) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	joined, ok := evt.InnerEvent.Data.(*slackevents.MemberJoinedChannelEvent)
	if !ok || w.cfg.OtherBotUserID != "" || joined.Channel != w.cfg.RoomChannelID {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	user, err := w.bot(ctx, joined.User)
	if err != nil {
		w.log.Printf("teammate: %v", err)
		return
	}
	if user != nil {
		w.offer(user)
	}
}

// offerInRoom offers the other bot already in the room, if there is exactly one.
// A member slack won't tell of could be a second one, so then nothing is offered.
func (w *teammateWatch) offerInRoom(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	members, err := onboard.RoomMembers(ctx, w.api, w.cfg.RoomChannelID)
	if err != nil {
		w.log.Printf("teammate: %v", err)
		return
	}
	self, err := w.selfID(ctx)
	if err != nil {
		w.log.Printf("teammate: %v", err)
		return
	}
	var found []*slack.User
	for _, id := range members {
		if id == self {
			continue
		}
		user, err := w.bot(ctx, id)
		if err != nil {
			w.log.Printf("teammate: %v", err)
			return
		}
		if user == nil {
			continue
		}
		if found = append(found, user); len(found) > 1 {
			return
		}
	}
	if len(found) == 1 {
		w.offer(found[0])
	}
}

// selfID is our bot's user id.
func (w *teammateWatch) selfID(ctx context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.self == "" {
		auth, err := w.api.AuthTestContext(ctx)
		if err != nil {
			return "", fmt.Errorf("auth.test: %w", err)
		}
		w.self = auth.UserID
	}
	return w.self, nil
}

// bot is the user id, if that is a bot other than ours; nil is that it isn't.
func (w *teammateWatch) bot(ctx context.Context, id string) (*slack.User, error) {
	self, err := w.selfID(ctx)
	if err != nil {
		return nil, err
	}
	user, err := w.api.GetUserInfoContext(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("users.info %s: %w", id, err)
	}
	if len(onboard.Bots([]slack.User{*user}, []string{user.ID}, self)) == 0 {
		return nil, nil
	}
	return user, nil
}

// offer offers the sink the bot user.
func (w *teammateWatch) offer(user *slack.User) {
	w.sink.Offer(app.Teammate{
		State: app.TeammateOffer,
		User:  user.ID,
		Name:  cmp.Or(user.Profile.DisplayName, user.Name),
	})
}

// Interactive does nothing: the offer is taken on the app's page.
func (w *teammateWatch) Interactive(context.Context, slack.InteractionCallback) {}

// handlers gives each event to every handler, in order.
type handlers []slackx.Handler

func (hs handlers) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	for _, h := range hs {
		h.EventsAPI(ctx, evt)
	}
}

func (hs handlers) Interactive(ctx context.Context, cb slack.InteractionCallback) {
	for _, h := range hs {
		h.Interactive(ctx, cb)
	}
}

var errNotWired = errors.New("posting isn't wired for this yet")

// roomPoster posts for the room, and tells an asker their question was rejected.
type roomPoster interface {
	home.Poster
	home.Decliner
}

// kindPoster sends what home asks about an item to whoever does that for its
// kind: reviews to the review service, everything else, held conversation drafts
// included, to the room. Without a room only reviews are wired.
type kindPoster struct {
	review home.Poster
	room   roomPoster
}

// to is who handles items of kind.
func (p kindPoster) to(kind inbox.Kind) (home.Poster, error) {
	switch {
	case kind == inbox.KindReview:
		return p.review, nil
	case p.room == nil:
		return nil, errNotWired
	}
	return p.room, nil
}

func (p kindPoster) Post(ctx context.Context, post home.Post) error {
	to, err := p.to(post.Item.Kind)
	if err != nil {
		return err
	}
	return to.Post(ctx, post)
}

func (p kindPoster) Redraft(ctx context.Context, it inbox.Item, note string) error {
	to, err := p.to(it.Kind)
	if err != nil {
		return err
	}
	return to.Redraft(ctx, it, note)
}

func (p kindPoster) Stop(ctx context.Context, it inbox.Item) error {
	to, err := p.to(it.Kind)
	if err != nil {
		return err
	}
	return to.Stop(ctx, it)
}

// Decline tells a question's asker it was rejected. Without a room there is
// nobody to tell.
func (p kindPoster) Decline(ctx context.Context, it inbox.Item) error {
	if p.room == nil {
		return nil
	}
	return p.room.Decline(ctx, it)
}

// newHome builds the waiting area: the inbox, the personas, their settings, the
// handler of the owner's home tab and the pr reviews it posts through. It does
// not call slack. Nothing posts for the room until newRoom wires it.
func newHome(cfg *config.Config, api *slack.Client, logger *log.Logger) (*home.Service, *review.Service, error) {
	var timeout time.Duration // zero is the review default
	if cfg.ReviewTimeout != "" {
		d, err := time.ParseDuration(cfg.ReviewTimeout)
		if err != nil {
			return nil, nil, fmt.Errorf("review_timeout: %w", err)
		}
		timeout = d
	}
	opt := inbox.Options{DefaultBudget: cfg.DefaultBudget}
	var in *inbox.Inbox
	var save func() error
	if cfg.StateDir == "" {
		in = inbox.New(opt)
		logger.Printf("no state_dir: the inbox is kept in memory only")
	} else {
		var err error
		if in, err = inbox.Open(cfg.StateDir, opt); err != nil {
			return nil, nil, err
		}
		save = in.Save
	}
	personas := persona.New(in, persona.Defaults(cfg.RoomChannelID, cfg.ReviewChannelID))
	pub := &home.Publisher{API: api, UserID: cfg.OwnerUserID, Clock: home.SystemClock{}, Log: logger}
	svc := &home.Service{
		Inbox:     in,
		Personas:  personas,
		API:       api,
		Publisher: pub,
		OwnerID:   cfg.OwnerUserID,
		// The room is a channel the owner and the bot are both in.
		NoticeChannel: cfg.RoomChannelID,
		Build:         func() home.State { return buildState(cfg, in, personas, time.Now()) },
		Save:          save,
		Log:           logger,
		Settings: &persona.Settings{
			Store:    in,
			Personas: personas,
			Room:     cfg.RoomChannelID,
			Review:   cfg.ReviewChannelID,
			Owner:    cfg.OwnerUserID, // until slack says what the owner is called
			Other:    teammate,
			About:    func(id string) string { return about(cfg, id) },
		},
	}
	dir := &directory{api: api, owner: cfg.OwnerUserID, svc: svc, log: logger}
	svc.Identify = dir.identify
	svc.Channels = dir.channels
	pub.Render = func() slack.HomeTabViewRequest { return svc.View(time.Now()) }
	reviews := &review.Service{
		Inbox:     in,
		Personas:  personas,
		API:       api,
		Runner:    review.OSRunner{},
		OwnerID:   cfg.OwnerUserID,
		ChannelID: cfg.ReviewChannelID,
		Timeout:   timeout,
		Changed:   pub.Changed,
		Save:      save,
		Log:       logger,
	}
	svc.Poster = kindPoster{review: reviews}
	return svc, reviews, nil
}

// about describes a channel on the settings tab.
func about(cfg *config.Config, id string) string {
	switch id {
	case cfg.RoomChannelID:
		return "the room"
	case cfg.ReviewChannelID:
		return "pr reviews · 👀 or @-mention"
	}
	return ""
}

// directory asks slack what the settings tab needs to know. Only the goroutine
// handling slack's events calls it.
type directory struct {
	api   *slack.Client
	owner string
	svc   *home.Service
	log   *log.Logger

	teamURL string
	known   bool // every name has been looked up
}

// identify tells the service who the bot and the owner are. It asks again on each
// call until both lookups have succeeded.
func (d *directory) identify(ctx context.Context) {
	if d.known {
		return
	}
	auth, err := d.api.AuthTestContext(ctx)
	if err != nil {
		d.log.Printf("auth.test: %v", err)
		return
	}
	d.teamURL = auth.URL
	d.svc.BotUserID = auth.UserID

	name := d.owner
	user, err := d.api.GetUserInfoContext(ctx, d.owner)
	if err != nil {
		d.log.Printf("users.info %s: %v", d.owner, err)
	} else {
		name = cmp.Or(user.Profile.DisplayName, user.Name, d.owner)
		d.known = true
	}
	d.svc.Settings.SetNames(name, auth.User)
}

// channels lists the public and private channels the bot is in.
func (d *directory) channels(ctx context.Context) ([]persona.ChannelRef, error) {
	channels, err := onboard.Channels(ctx, d.api)
	if err != nil {
		return nil, err
	}
	var out []persona.ChannelRef
	for _, c := range channels {
		ref := persona.ChannelRef{ID: c.ID, Name: strings.TrimPrefix(c.Label, "#")}
		if d.teamURL != "" {
			ref.URL = d.teamURL + "archives/" + c.ID
		}
		out = append(out, ref)
	}
	return out, nil
}

// newRoom wires the room to the waiting area; reviews keep posting through
// reviews. The room has no claude until wireRoom gives it one. Call it before
// any of them handles anything.
func newRoom(cfg *config.Config, api *slack.Client, svc *home.Service, reviews *review.Service,
	logger *log.Logger) *room.Room {
	rm := &room.Room{
		Inbox:          svc.Inbox,
		Personas:       svc.Personas,
		API:            api,
		RoomChannelID:  cfg.RoomChannelID,
		OwnerUserID:    cfg.OwnerUserID,
		OtherBotUserID: cfg.OtherBotUserID,
		DefaultBudget:  cfg.DefaultBudget,
		Changed:        svc.Publisher.Changed,
		Save:           svc.Save,
		Log:            logger,
	}
	rm.Bridge = notPlugged{}
	svc.Poster = kindPoster{review: reviews, room: rm}
	build := svc.Build
	svc.Build = func() home.State { return markLine(build(), rm.Connected(), heldLine(rm.Bridge)) }
	return rm
}
