package app

// This file is the slack side beside the chat: it runs it once seat.json is
// saved, tells the page how the connection is, and takes the offer of the
// teammate's bot.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"veganizer/internal/onboard"
)

// The strip's words for slack. The page takes the first as well and any other as
// bad.
const (
	slackConnected = "connected"
	slackRefused   = "token refused"
	slackDown      = "no connection · retrying"
)

// The states of a Teammate. The empty one is that nothing is known.
const (
	TeammateOffer = "offer"
	TeammateAdded = "added"
)

// SlackState is how the seat's connection to slack is.
type SlackState struct {
	Connected     bool
	Bot, Room     string    // the bot's user name and the room's name, without the @ and #; empty is unknown
	Retries       int       // failures since it was last up
	Since         time.Time // the first of them
	Refused, Said string    // the token slack turned away, "bot", "app" or "both", and slack's code; empty is none
	TeamID, AppID string    // empty is unknown
}

// Teammate is the other seat's bot: TeammateOffer is one that joined the room and
// can be added, TeammateAdded the one seat.json names, and an empty State is
// nothing known. User is its user id, and Name what slack calls it, which may be
// unknown.
type Teammate struct {
	State string `json:"state"`
	User  string `json:"user"`
	Name  string `json:"name"`
}

// SlackSink is what the slack side tells the app. Its methods may be called from
// any goroutine.
type SlackSink interface {
	SlackState(SlackState)
	Offer(Teammate)
}

// slackView is what the page is told about slack.
type slackView struct {
	word        string   // the strip's; empty until the first report
	bot, room   string   // as in SlackState
	team, appID string   // as in SlackState: they make the way to the home tab
	trouble     *Trouble // what stands wrong; nil is nothing
}

// homeTab is the way to the app's home tab, in slack's app and in a browser. Both
// are empty while the team or the app isn't known.
func (v slackView) homeTab() (app, web string) {
	if v.team == "" || v.appID == "" {
		return "", ""
	}
	// the web one's shape hasn't been checked against the real slack
	return "slack://app?team=" + url.QueryEscape(v.team) + "&id=" + url.QueryEscape(v.appID) + "&tab=home",
		"https://app.slack.com/client/" + url.PathEscape(v.team) + "/app/" + url.PathEscape(v.appID)
}

// viewOf is st as the page is told it.
func viewOf(st SlackState) slackView {
	v := slackView{word: slackConnected, bot: st.Bot, room: st.Room, team: st.TeamID, appID: st.AppID}
	switch {
	case st.Connected:
	case st.Refused != "":
		v.word = slackRefused
		v.trouble = refusedCard(st.Refused, st.AppID)
	default:
		v.word = slackDown
		v.trouble = &Trouble{
			Key:   "no_slack",
			Title: "can't reach slack. trying again every few seconds.",
			Line: "usually the wi-fi or a vpn. you can still talk to claude; " +
				"room questions arrive once slack's back.",
			Retry: st.Retries,
			Since: st.Since.Local().Format("15:04"),
		}
	}
	return v
}

// refusedCard is the card for the token, or tokens, that slack turned away: token
// is "bot", "app" or "both", and appID the app's, if known.
func refusedCard(token, appID string) *Trouble {
	title := "slack turned your " + token + " token away."
	if token == "both" {
		title = "slack turned both your tokens away."
	}
	card := &Trouble{
		Key:   "token_refused",
		Title: title,
		Line: "it was revoked or regenerated in slack. the room comes back once the seat has a fresh one. " +
			"your chat with claude carries on.",
		Token: token,
	}
	if appID != "" {
		card.Link = "https://api.slack.com/apps/" + appID + "/general"
	}
	return card
}

// SlackState puts how slack is on the strip, and what is wrong with it in the
// chat.
func (c *chat) SlackState(st SlackState) {
	v := viewOf(st)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slack = v
	c.publishLocked(KindStatus, c.statusDataLocked())
	if v.trouble != nil {
		c.publishLocked(KindTrouble, *v.trouble)
	}
}

// Offer keeps what is known of the teammate's bot and puts it on the rail.
func (c *chat) Offer(t Teammate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// a slack side that starts again knows the added bot by its id only
	if t.Name == "" && t.User == c.teammate.User {
		t.Name = c.teammate.Name
	}
	c.teammate = t
	c.publishLocked(KindStatus, c.statusDataLocked())
}

var errNotOffered = errors.New("that bot isn't on offer")

// accept saves the offered bot, user, as the teammate's and starts the slack side
// again, which reads it.
func (c *chat) accept(user string) error {
	c.seatFile.Lock()
	defer c.seatFile.Unlock()
	c.mu.Lock()
	offer := c.teammate
	c.mu.Unlock()
	if offer.State != TeammateOffer || offer.User != user {
		return errNotOffered
	}
	if err := onboard.SetOtherBot(c.configPath, user); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	offer.State = TeammateAdded
	c.teammate = offer
	c.publishLocked(KindStatus, c.statusDataLocked())
	c.kickSlack()
	return nil
}

// postAccept takes the rail's "add the bot".
func (c *chat) postAccept(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User string `json:"user"`
	}
	if !readChat(w, r, &in) {
		return
	}
	switch err := c.accept(in.User); {
	case errors.Is(err, errNotOffered):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		c.log.Printf("chat: add the teammate's bot: %v", err)
		http.Error(w, "that didn't save: "+err.Error(), http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// kickSlack has the slack side start, or start again, so that it reads seat.json
// afresh. It doesn't wait for that.
func (s *server) kickSlack() {
	select {
	case s.kick <- struct{}{}:
	default: // one is waiting already, or there is no slack side
	}
}

// runSlack runs side, telling sink, once seat.json is saved and until ctx is done.
// A kick ends the run under way, waits for it and starts another. One that ends by
// itself waits for a kick.
func (s *server) runSlack(ctx context.Context, side func(context.Context, SlackSink) error, sink SlackSink) {
	for ctx.Err() == nil {
		if !s.setUp.Load() {
			select {
			case <-s.kick:
			case <-ctx.Done():
			}
			continue
		}
		// the run that starts here reads whatever a waiting kick was for
		select {
		case <-s.kick:
		default:
		}
		run, cancel := context.WithCancel(ctx)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			if err := side(run, sink); err != nil && run.Err() == nil {
				s.logger().Printf("slack: %v", err)
			}
		}()
		select {
		case <-s.kick:
		case <-ctx.Done():
		}
		cancel()
		<-ended
	}
}
