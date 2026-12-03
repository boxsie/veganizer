package app

// This file is the seat's side of the settings screen: what its rows show, asked
// afresh each time, and what their actions do, quit and setup opened again among
// them. None of it touches what the room's claude may use.

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"

	"veganizer/internal/claude"
	"veganizer/internal/config"
	"veganizer/internal/machine"
	"veganizer/internal/onboard"
	"veganizer/internal/seatmcp"
)

// settingsView is what /api/settings answers. Tokens are in it only as
// onboard.Mask shows them.
type settingsView struct {
	Config   string `json:"config"`    // seat.json's path
	BotToken string `json:"bot_token"` // masked
	AppToken string `json:"app_token"` // masked
	Owner    string `json:"owner_user_id"`
	Room     string `json:"room_channel_id"`
	Review   string `json:"review_channel_id"` // empty is no reviews
	Other    string `json:"other_bot_user_id"` // empty is no other bot
	Project  string `json:"project_dir"`
	RoomDir  string `json:"room_dir"`

	// what slack calls the owner and the reviews channel, or their ids where it
	// can't be asked
	OwnerName  string `json:"owner_name"`
	ReviewName string `json:"review_name"` // empty is no reviews

	// as in Status
	SlackBot  string   `json:"slack_bot"`
	SlackRoom string   `json:"slack_room"`
	Teammate  Teammate `json:"teammate"`
	Recent    []string `json:"recent"`

	Claude machine.ClaudeStatus `json:"claude"`
	Gh     machine.GhStatus     `json:"gh"`

	Rules map[string][]string `json:"rules"` // the saved always-allow rules, by folder
	Fixed []string            `json:"fixed"` // allowed in every folder, and not removable
}

// settings reads seat.json, asks the chat how it stands, asks claude and gh how
// they are, telling the room of a claude that is well, and asks slack for the
// names it hasn't given yet.
func (s *server) settings(ctx context.Context) settingsView {
	saved := s.saved()
	c := s.chat
	c.mu.Lock()
	status := c.statusDataLocked()
	c.mu.Unlock()
	// gh gets as long as claude does
	asked, cancel := context.WithTimeout(ctx, claudeTimeout)
	howClaude := s.machine.ClaudeStatus(asked)
	cancel()
	c.sawClaude(howClaude)
	asked, cancel = context.WithTimeout(ctx, claudeTimeout)
	howGh := s.machine.GhStatus(asked)
	cancel()
	owner, review := saved.OwnerUserID, saved.ReviewChannelID
	if api, _, ok := c.slackClient(); ok {
		owner, review = c.names.user(ctx, api, owner), c.names.channel(ctx, api, review)
	}
	return settingsView{
		Config:     s.configPath,
		BotToken:   onboard.Mask(saved.BotToken),
		AppToken:   onboard.Mask(saved.AppToken),
		Owner:      saved.OwnerUserID,
		Room:       saved.RoomChannelID,
		Review:     saved.ReviewChannelID,
		Other:      saved.OtherBotUserID,
		Project:    saved.ProjectDir,
		RoomDir:    saved.RoomDir,
		OwnerName:  owner,
		ReviewName: review,
		SlackBot:   status.SlackBot,
		SlackRoom:  status.SlackRoom,
		Teammate:   status.Teammate,
		Recent:     status.Recent,
		Claude:     howClaude,
		Gh:         howGh,
		Rules:      c.store.savedRules(),
		Fixed:      seatmcp.DefaultRules,
	}
}

// getSettings is the settings as they are now.
func (s *server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settings(r.Context()))
}

// postSettingsCheck takes the claude row's check again.
func (s *server) postSettingsCheck(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readChat(w, r, &in) {
		return
	}
	s.chat.forgetProbe()
	writeJSON(w, http.StatusOK, s.settings(r.Context()))
}

// forgetProbe drops what the chat's driver found out about claude, so that the
// next start asks again, after a `claude update` say. A live claude is left as it
// is.
func (c *chat) forgetProbe() {
	c.op.Lock()
	defer c.op.Unlock()
	c.driver = &claude.Driver{Host: c.host}
}

// postSettingsRule removes one saved always-allow rule from one folder.
func (s *server) postSettingsRule(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Folder string `json:"folder"`
		Rule   string `json:"rule"`
	}
	if !readChat(w, r, &in) {
		return
	}
	if in.Folder == "" || in.Rule == "" || slices.Contains(seatmcp.DefaultRules, in.Rule) {
		http.Error(w, unreadable, http.StatusBadRequest)
		return
	}
	if err := s.chat.removeRule(in.Folder, in.Rule); err != nil {
		s.chat.log.Printf("chat: remove a rule: %v", err)
		http.Error(w, "it's off until the seat stops, but that didn't save: "+err.Error(),
			http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, s.settings(r.Context()))
}

// removeRule takes rule away from folder: from what the permission check matches,
// and from chat.json. A failure to write leaves it off for this run only.
func (c *chat) removeRule(folder, rule string) error {
	c.mu.Lock() // as answer holds it while it saves one
	defer c.mu.Unlock()
	c.perm.Rules.Remove(folder, rule)
	return c.store.removeRule(folder, rule)
}

// postSettingsRoom moves the room folder to the one named, one of the recent
// ones, or to the one chosen in the os's own picker.
func (s *server) postSettingsRoom(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Dir    string `json:"dir"`
		Choose bool   `json:"choose"`
	}
	if !readChat(w, r, &in) {
		return
	}
	if in.Choose == (in.Dir != "") {
		http.Error(w, unreadable, http.StatusBadRequest)
		return
	}
	c, dir := s.chat, in.Dir
	switch {
	case in.Choose:
		// the picker stays open for a tab that reloads, and closes with the seat
		chosen, err := c.machine.PickFolder(c.ctx)
		if err != nil {
			c.log.Printf("room: folder picker: %v", err)
			http.Error(w, "the folder picker didn't work: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if chosen == "" { // cancelled
			w.WriteHeader(http.StatusNoContent)
			return
		}
		dir = chosen
	case !slices.Contains(c.store.recent(), filepath.Clean(dir)):
		http.Error(w, unreadable, http.StatusBadRequest)
		return
	}
	if err := c.setRoomDir(dir); err != nil {
		c.log.Printf("room: move the room folder: %v", err)
		http.Error(w, "that didn't save: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, s.settings(r.Context()))
}

// setRoomDir makes dir, a whole path, the room folder in seat.json and on the
// page. The room's claude reads it at its next turn. The chat and its folder stay
// as they are.
func (c *chat) setRoomDir(dir string) error {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("%q isn't a whole path", dir)
	}
	c.seatFile.Lock()
	defer c.seatFile.Unlock()
	if err := onboard.SetRoomDir(c.configPath, dir); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roomFolder = dir
	c.publishLocked(KindStatus, c.statusDataLocked())
	return nil
}

// postQuit stops the seat, as a signal does.
func (s *server) postQuit(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readChat(w, r, &in) {
		return
	}
	w.WriteHeader(http.StatusNoContent) // the stop waits for this to be sent
	s.quit()
}

// getSetupAgain is the setup screens on a seat that may be set up already: where
// the settings' change and replace lead.
func (s *server) getSetupAgain(w http.ResponseWriter, _ *http.Request) {
	s.render(w, false)
}

// postReopen readies setup to be gone through again from the step asked for. A box
// with nothing in it takes the saved token, checked as a pasted one is, and the
// picks are the saved ones.
func (s *server) postReopen(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Step int `json:"step"`
	}
	if err := readJSON(w, r, &in); err != nil || in.Step < 2 || in.Step > 4 {
		writeJSON(w, http.StatusBadRequest, outcome{Fix: unreadable})
		return
	}
	saved := s.saved()
	for _, box := range []struct{ kind, token string }{
		{onboard.Bot, saved.BotToken},
		{onboard.App, saved.AppToken},
	} {
		if box.token != "" && s.setup.empty(box.kind) {
			s.checkToken(r.Context(), box.kind, box.token)
		}
	}
	// after the tokens: a bot token that is new to its box clears the picks
	s.setup.refill(saved)
	s.setup.change(nil, &in.Step)
	writeJSON(w, http.StatusOK, s.setup.view())
}

// empty reports whether kind's box holds no token.
func (st *setupState) empty(kind string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.box(kind).token == ""
}

// refill makes the picks what saved has, over any held from before: seat.json may
// have moved on since, with a folder switched or a teammate's bot added.
func (st *setupState) refill(saved config.Config) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.picks = picks{
		Owner:  saved.OwnerUserID,
		Room:   saved.RoomChannelID,
		Review: saved.ReviewChannelID,
		Other:  saved.OtherBotUserID,
		Folder: saved.ProjectDir,
	}
	st.noBot, st.noPRs = false, false
}

// follow switches the chat to the project folder seat.json names now, if it shows
// another. A chat that shows none yet finds it at its start.
func (c *chat) follow() {
	dir, _, err := c.project()
	if err != nil {
		c.log.Printf("chat: %v", err)
		return
	}
	c.mu.Lock()
	shown := c.folder
	c.mu.Unlock()
	if shown == "" || shown == dir {
		return
	}
	if err := c.SwitchTo(dir); err != nil {
		c.log.Printf("chat: switch folders: %v", err) // the page has its card
	}
}
