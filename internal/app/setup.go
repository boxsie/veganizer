package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"veganizer/internal/onboard"
	slackapp "veganizer/slack"
)

const (
	// maxFirstName is how much of a first name is kept, in characters: what the
	// site's box takes.
	maxFirstName = 40

	// maxBody bounds a request's body. The most one carries is a token, far
	// shorter than this.
	maxBody = 4 << 10

	// checkTimeout is how long slack has to answer the check of one token.
	// Provisional: it hasn't been timed against the real slack.
	checkTimeout = 15 * time.Second

	// unreadable answers a request the page can't have meant to send.
	unreadable = "that didn't come through: reload this page and try again"
)

// setupState is how far setup has got. It is held for as long as the seat runs,
// so a reloaded tab finds it again, and none of it is written anywhere before
// the save.
type setupState struct {
	mu        sync.Mutex
	step      int // 1 to 4; zero is 1
	firstName string
	bot, app  tokenBox

	picks   picks    // what the third and fourth steps picked
	noBot   bool     // "none" was picked for the other bot: no saved one comes back
	noPRs   bool     // the same for the review channel
	listed  []string // the folders last listed for the fourth step
	waiting bool     // the bot is in no channel: the third step asks for an invite
	stale   bool     // the lists are to be asked for again
	joins   int      // invites seen
	watch   *watcher // waits for the invite; nil is no watch
}

// tokenBox is the token last pasted into one of the two boxes, and what checking
// it found.
type tokenBox struct {
	begun int // checks begun, so that an earlier one that ends late is dropped
	token string
	found onboard.Result
}

// setupView is what /api/setup answers. Tokens are in it only as onboard.Mask
// shows them.
type setupView struct {
	Step        int     `json:"step"`
	FirstName   string  `json:"first_name"`
	Name        string  `json:"name"` // the app's; empty keeps the manifest's names
	Count       int     `json:"count"`
	ManifestURL string  `json:"manifest_url"`
	Bot         botView `json:"bot"`
	App         appView `json:"app"`
	AppID       string  `json:"app_id"`
	AppName     string  `json:"app_name"`
	AppURL      string  `json:"app_url"` // the app's basic information page; empty without an app_id
	Picks       picks   `json:"picks"`
	Waiting     bool    `json:"waiting"` // on the third step, for an invite to the first channel
	Stale       bool    `json:"stale"`   // the lists have changed since they were last asked for
}

type botView struct {
	OK        bool   `json:"ok"`
	Token     string `json:"token"`
	Bot       string `json:"bot"`
	Workspace string `json:"workspace"`
	Fix       string `json:"fix"`
}

type appView struct {
	OK    bool   `json:"ok"`
	Token string `json:"token"`
	Fix   string `json:"fix"`
}

// tokenAnswer is what POST /api/setup/token answers. Bot, Workspace and AppID are
// the bot token's, whichever box was checked, and empty unless that one works.
type tokenAnswer struct {
	OK        bool   `json:"ok"`
	Bot       string `json:"bot"`
	Workspace string `json:"workspace"`
	AppID     string `json:"app_id"`
	Fix       string `json:"fix"`
}

// box is the box for kind, onboard.Bot or onboard.App. The lock must be held.
func (st *setupState) box(kind string) *tokenBox {
	if kind == onboard.App {
		return &st.app
	}
	return &st.bot
}

// ready reports whether both tokens work. The lock must be held.
func (st *setupState) ready() bool { return st.bot.found.OK && st.app.found.OK }

// begin notes that a check of kind's box is starting and returns its turn.
func (st *setupState) begin(kind string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	b := st.box(kind)
	b.begun++
	return b.begun
}

// keep holds token and what checking it found, unless a later check of the same
// box has begun since. It returns the answer to the check.
func (st *setupState) keep(kind string, turn int, token string, found onboard.Result) tokenAnswer {
	st.mu.Lock()
	defer st.mu.Unlock()
	if b := st.box(kind); b.begun == turn {
		if kind == onboard.Bot && b.token != token {
			// another bot may see other people and channels
			st.picks = picks{Folder: st.picks.Folder}
			st.noBot, st.noPRs = false, false
		}
		b.token, b.found = token, found
		st.step = max(st.step, 2)
		if !st.ready() {
			st.step = 2 // the third step needs both
		}
		st.endWatch() // it may be watching with a token that has gone
		st.waiting = false
	}
	answer := tokenAnswer{OK: found.OK, Fix: found.Fix}
	bot := found
	if kind == onboard.App {
		bot = st.bot.found
	}
	if bot.OK {
		answer.Bot, answer.Workspace, answer.AppID = bot.Bot, bot.Workspace, bot.AppID
	}
	return answer
}

// change takes a first name, a step to go to, or both; nil leaves one as it is.
// The third step is only reached once both tokens work, and the fourth once the
// owner and the room are picked too. Leaving the third drops the invite watch.
func (st *setupState) change(firstName *string, step *int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if firstName != nil {
		name := []rune(*firstName)
		st.firstName = string(name[:min(len(name), maxFirstName)])
	}
	if step == nil {
		return
	}
	picked := st.picks.Owner != "" && st.picks.Room != ""
	if *step == 1 || *step == 2 || *step == 3 && st.ready() || *step == 4 && st.ready() && picked {
		st.step = *step
	}
	if st.step != 3 {
		st.endWatch()
		st.waiting = false
	}
}

func (st *setupState) view() setupView {
	st.mu.Lock()
	defer st.mu.Unlock()
	name := slackapp.Name(st.firstName)
	bot, app := st.bot.found, st.app.found
	v := setupView{
		Step:        max(st.step, 1),
		FirstName:   st.firstName,
		Name:        name,
		Count:       len(name),
		ManifestURL: slackapp.NewAppURL(slackapp.Rename(slackapp.Manifest, name)),
		Bot: botView{OK: bot.OK, Token: onboard.Mask(st.bot.token),
			Bot: bot.Bot, Workspace: bot.Workspace, Fix: bot.Fix},
		App:     appView{OK: app.OK, Token: onboard.Mask(st.app.token), Fix: app.Fix},
		Picks:   st.picks,
		Waiting: st.waiting,
		Stale:   st.stale,
	}
	// only bots.info names the app: without it there is no link, not a guess
	if bot.AppID != "" {
		v.AppID, v.AppName = bot.AppID, bot.AppName
		v.AppURL = "https://api.slack.com/apps/" + bot.AppID + "/general"
	}
	return v
}

// getSetup is where setup has got to.
func (s *server) getSetup(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.setup.view())
}

// postSetup takes the first name and the step the page is on.
func (s *server) postSetup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FirstName *string `json:"first_name"`
		Step      *int    `json:"step"`
	}
	if err := readJSON(w, r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, tokenAnswer{Fix: unreadable})
		return
	}
	s.setup.change(in.FirstName, in.Step)
	writeJSON(w, http.StatusOK, s.setup.view())
}

// postToken checks a pasted token with slack and holds it with what was found.
func (s *server) postToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind  string `json:"kind"`
		Token string `json:"token"`
	}
	// the decoder's error isn't passed on: it can quote what was sent
	if err := readJSON(w, r, &in); err != nil || in.Kind != onboard.Bot && in.Kind != onboard.App {
		writeJSON(w, http.StatusBadRequest, tokenAnswer{Fix: unreadable})
		return
	}
	writeJSON(w, http.StatusOK, s.checkToken(r.Context(), in.Kind, strings.TrimSpace(in.Token)))
}

// checkToken asks slack about token and holds it in kind's box with what was
// found. It returns the answer to the check. ctx ending doesn't end it.
func (s *server) checkToken(ctx context.Context, kind, token string) tokenAnswer {
	turn := s.setup.begin(kind)
	// a tab that reloads meanwhile still finds the result
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	defer cancel()
	found := onboard.Slack{APIURL: s.slackAPI}.Check(ctx, kind, token)
	answer := s.setup.keep(kind, turn, token, found)
	if s.log != nil {
		verdict := "refused"
		if found.OK {
			verdict = "works"
		}
		s.log.Printf("setup: %s token %s: %s", kind, onboard.Mask(token), verdict)
	}
	return answer
}

// readJSON reads a request's body, of no more than maxBody, into v.
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the browser has gone
}
