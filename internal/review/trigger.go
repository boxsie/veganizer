// Package review turns the owner's 👀 or @-mention on a pull request link into
// a claude review draft, and posts it as a thread reply once the owner approves.
package review

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// eyes is the reaction that asks for a review.
const eyes = "eyes"

var prURL = regexp.MustCompile(`https://github\.com/([A-Za-z0-9-]+)/([A-Za-z0-9._-]+)/pull/([0-9]+)`)

// PR is a pull request and the slack thread its review is posted to.
type PR struct {
	Owner, Repo       string
	Number            int
	URL               string
	Channel, ThreadTS string
}

// key names the pull request; github ignores the case of owners and repos.
func (p PR) key() string {
	return strings.ToLower(p.Owner+"/"+p.Repo) + "#" + strconv.Itoa(p.Number)
}

// parsePR returns the first pull request linked in text.
func parsePR(text string) (PR, bool) {
	m := prURL.FindStringSubmatch(text)
	if m == nil {
		return PR{}, false
	}
	n, err := strconv.Atoi(m[3])
	if err != nil {
		return PR{}, false
	}
	return PR{Owner: m[1], Repo: m[2], Number: n, URL: m[0]}, true
}

// SlackAPI is the part of the slack client reviews use.
type SlackAPI interface {
	PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error)
	GetConversationHistoryContext(ctx context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error)
}

// Service starts, runs and posts pr reviews. It is a slackx.Handler and the
// home.Poster of review items. Set the exported fields before the first call.
type Service struct {
	Inbox    *inbox.Inbox
	Personas *persona.Personas
	API      SlackAPI
	Runner   Runner
	OwnerID  string // the only user who can ask for a review
	// ChannelID is the review channel, the only place one can be asked for;
	// empty turns reviews off.
	ChannelID string
	Timeout   time.Duration // of the claude run; DefaultTimeout when zero
	TempBase  string        // where checkouts are made; os.TempDir when empty
	Changed   func()        // optional; run after a change
	Save      func() error  // optional; run after a change
	Log       *log.Logger   // optional

	mu sync.Mutex
	// prs and jobs are keyed by item id and are not saved: a restart forgets
	// them.
	prs  map[string]PR
	jobs map[string]*job
}

// EventsAPI starts a review on the owner's 👀 or @-mention in the review
// channel.
func (s *Service) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	switch ev := evt.InnerEvent.Data.(type) {
	case *slackevents.ReactionAddedEvent:
		s.reaction(ctx, *ev)
	case slackevents.ReactionAddedEvent:
		s.reaction(ctx, ev)
	case *slackevents.AppMentionEvent:
		s.mention(ctx, *ev)
	case slackevents.AppMentionEvent:
		s.mention(ctx, ev)
	}
}

// Interactive ignores clicks: home handles them and calls the Poster methods.
func (s *Service) Interactive(context.Context, slack.InteractionCallback) {}

func (s *Service) asks(user, channel string) bool {
	return user == s.OwnerID && s.ChannelID != "" && channel == s.ChannelID
}

func (s *Service) reaction(ctx context.Context, ev slackevents.ReactionAddedEvent) {
	if ev.Reaction != eyes || !s.asks(ev.User, ev.Item.Channel) {
		return
	}
	s.startFromMessage(ctx, ev.Item.Timestamp)
}

func (s *Service) mention(ctx context.Context, ev slackevents.AppMentionEvent) {
	if !s.asks(ev.User, ev.Channel) {
		return
	}
	if pr, ok := parsePR(ev.Text); ok {
		pr.Channel, pr.ThreadTS = s.ChannelID, ev.ThreadTimeStamp
		if pr.ThreadTS == "" {
			pr.ThreadTS = ev.TimeStamp
		}
		s.start(pr)
		return
	}
	if ev.ThreadTimeStamp != "" {
		s.startFromMessage(ctx, ev.ThreadTimeStamp)
	}
}

// startFromMessage reviews the pull request linked in the review channel's
// top-level message at ts, if there is one.
func (s *Service) startFromMessage(ctx context.Context, ts string) {
	resp, err := s.API.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: s.ChannelID,
		Latest:    ts,
		Oldest:    ts,
		Inclusive: true,
		Limit:     1,
	})
	if err != nil {
		s.logf("review: read message %s: %v", ts, err)
		return
	}
	if len(resp.Messages) == 0 || resp.Messages[0].Timestamp != ts {
		s.logf("review: no channel message at %s", ts)
		return
	}
	if pr, ok := parsePR(resp.Messages[0].Text); ok {
		pr.Channel, pr.ThreadTS = s.ChannelID, ts
		s.start(pr)
	}
}

// start opens a review item for pr and runs it in the background, unless one is
// already open for that pull request.
func (s *Service) start(pr PR) {
	s.mu.Lock()
	id, ok := s.add(pr)
	if !ok {
		s.mu.Unlock()
		return
	}
	// Not the event's context: the review outlives the event that asked for it.
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{cancel: cancel, done: make(chan struct{})}
	if s.jobs == nil {
		s.jobs = map[string]*job{}
	}
	s.jobs[id] = j
	s.mu.Unlock()

	s.notify()
	go s.run(ctx, j, id, pr)
}

// add puts a new review item for pr in the inbox and returns its id. It resolves
// the pull request's earlier failed reviews. s.mu must be held.
func (s *Service) add(pr PR) (string, bool) {
	var failed []string
	for id, other := range s.prs {
		if other.key() != pr.key() {
			continue
		}
		it, ok := s.Inbox.Get(id)
		if !ok {
			continue
		}
		switch it.State {
		case inbox.StateReviewing, inbox.StateDraftReady, inbox.StateApproved:
			return "", false
		case inbox.StateCancelled:
			failed = append(failed, id)
		}
	}
	for _, id := range failed {
		if err := s.Inbox.Transition(id, inbox.StateResolved); err != nil {
			s.logf("review: resolve %s: %v", id, err)
		}
	}

	// Items are never removed, so an earlier review of this number, in this or
	// another repo, keeps its id.
	id := fmt.Sprintf("pr-%d", pr.Number)
	for n := 2; ; n++ {
		if _, taken := s.Inbox.Get(id); !taken {
			break
		}
		id = fmt.Sprintf("pr-%d-%d", pr.Number, n)
	}
	err := s.Inbox.Add(inbox.Item{
		ID:      id,
		Kind:    inbox.KindReview,
		Persona: s.Personas.For(s.ChannelID).ToInbox(),
	})
	if err != nil {
		s.logf("review: add %s: %v", id, err)
		return "", false
	}
	if s.prs == nil {
		s.prs = map[string]PR{}
	}
	s.prs[id] = pr
	return id, true
}

// notify saves and republishes after a change.
func (s *Service) notify() {
	if s.Save != nil {
		if err := s.Save(); err != nil {
			s.logf("review: save: %v", err)
		}
	}
	if s.Changed != nil {
		s.Changed()
	}
}

func (s *Service) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}
