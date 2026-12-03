package app

// This file is what slack calls what the seat otherwise knows by id: the page
// shows the names.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/config"
)

// nameTimeout is how long slack has to answer one lookup. Provisional: it hasn't
// been timed against the real slack.
const nameTimeout = 5 * time.Second

// slackNames keeps, for the life of the process, what slack calls its users and
// channels, and our bot's user id. A lookup that fails isn't kept: the next one
// asks again.
type slackNames struct {
	log *log.Logger // set before use

	// mu guards what follows. It isn't held while slack is asked.
	mu        sync.Mutex
	users     map[string]string // names, by user id
	channels  map[string]string // names with their #, by channel id
	selfToken string            // the bot token self was asked with
	self      string            // our bot's user id
}

// user is the name of the user id: the real name, or else the user name. It is id
// if slack gives neither, and empty for an empty id.
func (n *slackNames) user(ctx context.Context, api *slack.Client, id string) string {
	return n.name(ctx, &n.users, id, func(ctx context.Context) (string, error) {
		u, err := api.GetUserInfoContext(ctx, id)
		if err != nil {
			return "", fmt.Errorf("users.info: %w", err)
		}
		return cmp.Or(u.RealName, u.Name), nil
	})
}

// channel is the name of the channel id, as #name. It is id if slack gives none,
// and empty for an empty id.
func (n *slackNames) channel(ctx context.Context, api *slack.Client, id string) string {
	return n.name(ctx, &n.channels, id, func(ctx context.Context) (string, error) {
		ch, err := api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: id})
		if err != nil {
			return "", fmt.Errorf("conversations.info: %w", err)
		}
		if ch.Name == "" {
			return "", nil
		}
		return "#" + ch.Name, nil
	})
}

// name is id's name as kept has it, or else as ask answers, which is then kept.
// It is id when ask fails or answers nothing.
func (n *slackNames) name(ctx context.Context, kept *map[string]string, id string,
	ask func(context.Context) (string, error)) string {
	if id == "" {
		return ""
	}
	n.mu.Lock()
	name, found := (*kept)[id]
	n.mu.Unlock()
	if found {
		return name
	}
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	name, err := ask(ctx)
	if err == nil && name == "" {
		err = errors.New("slack gave no name")
	}
	if err != nil {
		n.log.Printf("slack: the name of %s: %v", id, err)
		return id
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if *kept == nil {
		*kept = map[string]string{}
	}
	(*kept)[id] = name
	return name
}

// bot is the user id of the bot that token, api's, is for. It is empty if slack
// doesn't say.
func (n *slackNames) bot(ctx context.Context, api *slack.Client, token string) string {
	n.mu.Lock()
	self, asked := n.self, n.selfToken
	n.mu.Unlock()
	if self != "" && asked == token {
		return self
	}
	ctx, cancel := context.WithTimeout(ctx, nameTimeout)
	defer cancel()
	auth, err := api.AuthTestContext(ctx)
	if err != nil {
		n.log.Printf("slack: our bot's user id: auth.test: %v", err)
		return ""
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.self, n.selfToken = auth.UserID, token
	return auth.UserID
}

// slackClient is a client of slack's web api with the bot token seat.json has
// now, and that token; false is none to be had.
func (c *chat) slackClient() (*slack.Client, string, bool) {
	cfg, err := config.Load(c.configPath)
	if err != nil || cfg.BotToken == "" {
		return nil, "", false
	}
	var options []slack.Option
	if c.slackAPI != "" {
		options = append(options, slack.OptionAPIURL(c.slackAPI))
	}
	return slack.New(cfg.BotToken, options...), cfg.BotToken, true
}
