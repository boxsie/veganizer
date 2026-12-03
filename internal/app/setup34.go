package app

// Setup's third and fourth steps: the picks, the wait for an invite, the project
// folder and the save.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/config"
	"veganizer/internal/machine"
	"veganizer/internal/onboard"
	"veganizer/internal/slackx"
)

const (
	// listsTimeout is how long slack has to answer for the third step's lists.
	// Provisional: it hasn't been timed against the real slack.
	listsTimeout = 30 * time.Second

	// claudeTimeout is how long claude has to say how it is. Provisional: no real
	// claude has been timed.
	claudeTimeout = 20 * time.Second
)

// Machine is what setup and the settings ask of the computer the seat runs on.
type Machine interface {
	ClaudeStatus(ctx context.Context) machine.ClaudeStatus
	GhStatus(ctx context.Context) machine.GhStatus
	PickFolder(ctx context.Context) (string, error) // "" and no error is a cancel
}

// picks is what the third and fourth steps picked; empty is nothing.
type picks struct {
	Owner  string `json:"owner"`
	Room   string `json:"room"`
	Review string `json:"review"`
	Other  string `json:"other"`
	Folder string `json:"folder"`
}

// listsView is what /api/setup/lists answers.
type listsView struct {
	Me      []onboard.Choice `json:"me"`
	Rooms   []onboard.Choice `json:"rooms"`
	Reviews []onboard.Choice `json:"reviews"`
	Bots    []onboard.Choice `json:"bots"` // in the picked room
	Bot     string           `json:"bot"`  // our bot's user name, for /invite
	Search  string           `json:"search"`
}

// projectView is what /api/setup/project answers.
type projectView struct {
	Folders []string             `json:"folders"`
	Claude  machine.ClaudeStatus `json:"claude"`
}

// outcome answers a request that didn't get what it asks for, and a save.
type outcome struct {
	OK  bool   `json:"ok"`
	Fix string `json:"fix"` // what is wrong; empty when OK
}

// watcher waits on slack's events for our bot to be invited to a channel.
type watcher struct {
	st     *setupState
	self   string // our bot's user id
	cancel context.CancelFunc
}

// EventsAPI picks the channel our bot has joined. Anyone else joining is none of
// setup's business.
func (w *watcher) EventsAPI(_ context.Context, evt slackevents.EventsAPIEvent) {
	joined, ok := evt.InnerEvent.Data.(*slackevents.MemberJoinedChannelEvent)
	if !ok || joined.User != w.self {
		return
	}
	w.st.invited(w, joined.Channel)
}

// Interactive does nothing: setup has no buttons in slack.
func (w *watcher) Interactive(context.Context, slack.InteractionCallback) {}

// invited picks the channel that w saw our bot invited to and ends the watch. A
// watch that has been dropped since changes nothing.
func (st *setupState) invited(w *watcher, channel string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.watch != w {
		return
	}
	st.picks.Room = channel
	st.waiting, st.stale = false, true
	st.joins++
	st.endWatch()
}

// endWatch drops the invite watch, if there is one. The lock must be held.
func (st *setupState) endWatch() {
	if st.watch != nil {
		st.watch.cancel()
		st.watch = nil
	}
}

// startWatch waits for our bot, self, to be invited to a channel, on a socket
// mode connection with the app token. One watch runs at a time, and none once the
// seat is stopping. The setup lock must be held.
func (s *server) startWatch(bot, app, self string) {
	parent := cmp.Or(s.serving, context.Background())
	if s.setup.watch != nil || parent.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	w := &watcher{st: &s.setup, self: self, cancel: cancel}
	s.setup.watch = w
	options := slackx.Options{
		BotToken: bot,
		AppToken: app,
		APIURL:   s.slackAPI,
		Handler:  w,
		Logger:   s.logger(),
	}
	s.watches.Go(func() {
		_ = slackx.Run(ctx, options) // only the cancel ends it
	})
}

// endWatches drops the invite watch and waits for every watch to be over. The
// serving context must be done, so that no other starts.
func (s *server) endWatches() {
	s.setup.mu.Lock()
	s.setup.endWatch()
	s.setup.mu.Unlock()
	s.watches.Wait()
}

// logger is the seat's log, or one that says nothing.
func (s *server) logger() *log.Logger {
	if s.log != nil {
		return s.log
	}
	return log.New(io.Discard, "", 0)
}

// saved is what seat.json holds now, only read. One that isn't there, or can't be
// read, holds nothing.
func (s *server) saved() config.Config {
	if s.configPath == "" {
		return config.Config{}
	}
	old, err := onboard.Saved(s.configPath)
	if err != nil {
		s.logger().Printf("setup: %v", err)
		return config.Config{}
	}
	return old
}

// preferred is held if choices has it, else saved if choices has that, else
// nothing.
func preferred(choices []onboard.Choice, held, saved string) string {
	for _, id := range []string{held, saved} {
		if id != "" && slices.ContainsFunc(choices, func(c onboard.Choice) bool { return c.ID == id }) {
			return id
		}
	}
	return ""
}

// listed is choices as json wants them: an empty list, never null.
func listed(choices []onboard.Choice) []onboard.Choice {
	return append([]onboard.Choice{}, choices...)
}

// askLists asks slack for the third step's lists. The bots are those in the room
// held, or else the saved one, if the bot is in it. It also returns our bot's
// user id and that room.
func (s *server) askLists(ctx context.Context, token, held, saved string) (
	lists listsView, self, room string, err error) {
	api, auth, err := onboard.Slack{APIURL: s.slackAPI}.AuthTest(ctx, token)
	if err != nil {
		return lists, "", "", err
	}
	users, err := api.GetUsersContext(ctx)
	if err != nil {
		return lists, "", "", fmt.Errorf("users.list: %w", err)
	}
	channels, err := onboard.Channels(ctx, api)
	if err != nil {
		return lists, "", "", err
	}
	var bots []onboard.Choice
	if room = preferred(channels, held, saved); room != "" {
		members, err := onboard.RoomMembers(ctx, api, room)
		if err != nil {
			return lists, "", "", err
		}
		bots = onboard.Bots(users, members, auth.UserID)
	}
	return listsView{
		Me:      listed(onboard.People(users)),
		Rooms:   listed(channels),
		Reviews: listed(channels),
		Bots:    listed(bots),
		Bot:     auth.User,
	}, auth.UserID, room, nil
}

// apply holds the picks that lists still has, and takes a saved one for what
// isn't picked. room is the one lists.Bots are in. While the bot is in no channel
// the room and what hangs on it are left alone. The lock must be held.
func (st *setupState) apply(lists listsView, room string, saved config.Config) {
	st.picks.Owner = preferred(lists.Me, st.picks.Owner, saved.OwnerUserID)
	if len(lists.Rooms) == 0 {
		return
	}
	st.picks.Room = preferred(lists.Rooms, st.picks.Room, saved.RoomChannelID)
	if !st.noPRs {
		st.picks.Review = preferred(lists.Reviews, st.picks.Review, saved.ReviewChannelID)
	}
	// bots of a room that has been picked away from say nothing about this one
	if st.picks.Room == room && !st.noBot {
		st.picks.Other = preferred(lists.Bots, st.picks.Other, saved.OtherBotUserID)
	}
}

// getLists answers the third step's lists. While the bot is in no channel, it
// also starts the watch for an invite.
func (s *server) getLists(w http.ResponseWriter, r *http.Request) {
	st := &s.setup
	st.mu.Lock()
	ready, bot, app := st.ready(), st.bot.token, st.app.token
	held, joins, name := st.picks.Room, st.joins, strings.TrimSpace(st.firstName)
	st.mu.Unlock()
	if !ready {
		writeJSON(w, http.StatusBadRequest, outcome{Fix: "both tokens have to work first: go back to the tokens"})
		return
	}
	saved := s.saved()
	ctx, cancel := context.WithTimeout(r.Context(), listsTimeout)
	defer cancel()
	lists, self, room, err := s.askLists(ctx, bot, held, saved.RoomChannelID)
	if err != nil {
		s.logger().Printf("setup: lists: %v", err)
		writeJSON(w, http.StatusBadGateway, outcome{Fix: "slack didn't give the lists: " + err.Error()})
		return
	}
	lists.Search = cmp.Or(name, saved.FirstName)

	st.mu.Lock()
	// a token pasted meanwhile makes these another bot's lists
	if st.ready() && st.bot.token == bot && st.app.token == app {
		st.apply(lists, room, saved)
		// an invite seen meanwhile may be missing from them
		unchanged := st.joins == joins
		switch {
		case len(lists.Rooms) > 0:
			st.waiting = false
			st.endWatch()
		case st.step == 3 && unchanged:
			st.waiting = true
			s.startWatch(bot, app, self)
		}
		if unchanged {
			st.stale = false
		}
	}
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, lists)
}

// postPick takes what was picked on the third step; what isn't sent stays as it
// is. An empty review channel or other bot is "none".
func (s *server) postPick(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Owner  *string `json:"owner"`
		Room   *string `json:"room"`
		Review *string `json:"review"`
		Other  *string `json:"other"`
	}
	if err := readJSON(w, r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, outcome{Fix: unreadable})
		return
	}
	st := &s.setup
	st.mu.Lock()
	if in.Owner != nil {
		st.picks.Owner = *in.Owner
	}
	if in.Room != nil {
		st.picks.Room = *in.Room
	}
	if in.Review != nil {
		st.picks.Review, st.noPRs = *in.Review, *in.Review == ""
	}
	if in.Other != nil {
		st.picks.Other, st.noBot = *in.Other, *in.Other == ""
	}
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, st.view())
}

// getProject answers the fourth step: the git folders on this machine and how
// claude is.
func (s *server) getProject(w http.ResponseWriter, r *http.Request) {
	folders := append([]string{}, s.folders()...)
	ctx, cancel := context.WithTimeout(r.Context(), claudeTimeout)
	defer cancel()
	claude := s.machine.ClaudeStatus(ctx)
	// setup opened again: the room may hold messages for a claude that is back
	if s.chat != nil {
		s.chat.sawClaude(claude)
	}
	saved := s.saved()

	st := &s.setup
	st.mu.Lock()
	st.listed = folders
	if st.picks.Folder == "" && slices.Contains(folders, saved.ProjectDir) {
		st.picks.Folder = saved.ProjectDir
	}
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, projectView{Folders: folders, Claude: claude})
}

// postFolder picks the project folder: one of those listed, or the one chosen in
// the os's own picker.
func (s *server) postFolder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Dir    string `json:"dir"`
		Choose bool   `json:"choose"`
	}
	if err := readJSON(w, r, &in); err != nil || in.Choose == (in.Dir != "") {
		writeJSON(w, http.StatusBadRequest, outcome{Fix: unreadable})
		return
	}
	st := &s.setup
	dir := in.Dir
	if in.Choose {
		// the picker stays open for a tab that reloads, and closes with the seat
		chosen, err := s.machine.PickFolder(cmp.Or(s.serving, context.Background()))
		if err != nil {
			s.logger().Printf("setup: folder picker: %v", err)
			writeJSON(w, http.StatusInternalServerError,
				outcome{Fix: "the folder picker didn't work: " + err.Error()})
			return
		}
		if chosen == "" { // cancelled
			writeJSON(w, http.StatusOK, st.view())
			return
		}
		dir = filepath.Clean(chosen) // the mac's ends in a slash
	}
	st.mu.Lock()
	if !in.Choose && !slices.Contains(st.listed, dir) {
		st.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, outcome{Fix: unreadable})
		return
	}
	st.picks.Folder = dir
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, st.view())
}

// postSave writes seat.json from what setup holds and opens the shop. How claude
// is doesn't come into it.
func (s *server) postSave(w http.ResponseWriter, _ *http.Request) {
	again := s.setUp.Load()
	status, answer := s.save()
	// setup opened again: the chat is running, and follows a folder picked anew
	if again && answer.OK && s.chat != nil {
		s.chat.follow()
	}
	writeJSON(w, status, answer)
}

// save is postSave's answer. A failure leaves seat.json as it was.
func (s *server) save() (int, outcome) {
	st := &s.setup
	st.mu.Lock()
	defer st.mu.Unlock()
	p := st.picks
	if !st.ready() || p.Owner == "" || p.Room == "" || p.Folder == "" {
		return http.StatusBadRequest, outcome{Fix: "pick yourself, the room and a project folder first"}
	}
	failed := func(err error) (int, outcome) {
		s.logger().Printf("setup: save: %v", err)
		return http.StatusInternalServerError, outcome{Fix: "that didn't save: " + err.Error()}
	}
	if s.configPath == "" {
		return failed(errors.New("there is nowhere to put seat.json"))
	}
	old, err := onboard.Saved(s.configPath)
	if err != nil {
		return failed(err)
	}
	name := strings.TrimSpace(st.firstName)
	if err := onboard.Save(s.configPath, filepath.Dir(s.configPath), onboard.Answers{
		OwnerUserID:     p.Owner,
		BotToken:        st.bot.token,
		AppToken:        st.app.token,
		RoomChannelID:   p.Room,
		ReviewChannelID: p.Review,
		OtherBotUserID:  p.Other,
		ProjectDir:      p.Folder,
		// the room folder is pinned: a later project folder doesn't move it
		RoomDir:   cmp.Or(old.RoomDir, p.Folder),
		FirstName: name,
	}); err != nil {
		return failed(err)
	}
	st.endWatch()
	st.waiting = false
	name = cmp.Or(name, old.FirstName)
	s.firstName.Store(&name) // ahead of setUp, which shows it
	s.setUp.Store(true)
	s.kickSlack()
	s.logger().Printf("setup: wrote %s", s.configPath)
	return http.StatusOK, outcome{OK: true}
}
