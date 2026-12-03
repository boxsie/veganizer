// Package onboard asks slack about what a new seat is set up from, and saves
// what was picked to seat.json, for the app's setup page.
package onboard

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/slack-go/slack"
)

// The kinds of token a seat needs.
const (
	Bot = "bot"
	App = "app"
)

const (
	botPrefix = "xoxb-"
	appPrefix = "xapp-"

	// dots stand for the hidden part of a token, however long it is.
	dots = "••••••••"
)

// Slack is the slack that gets asked.
type Slack struct {
	APIURL string // its web api; empty is the real one. Set by tests.
}

func (s Slack) options() []slack.Option {
	if s.APIURL == "" {
		return nil
	}
	return []slack.Option{slack.OptionAPIURL(s.APIURL)}
}

// AuthTest asks slack whether the bot token works. It returns the client for that
// token and who it belongs to.
func (s Slack) AuthTest(ctx context.Context, bot string) (*slack.Client, *slack.AuthTestResponse, error) {
	api := slack.New(bot, s.options()...)
	self, err := api.AuthTestContext(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("bot token (xoxb-) refused by auth.test: %w", err)
	}
	return api, self, nil
}

// OpenSocket asks slack whether the app token works, by asking for a socket mode
// address. It doesn't connect to it.
func (s Slack) OpenSocket(ctx context.Context, app string) error {
	api := slack.New("", append(s.options(), slack.OptionAppLevelToken(app))...)
	if _, _, err := api.StartSocketModeContext(ctx); err != nil {
		return fmt.Errorf("app token (xapp-) refused by apps.connections.open: %w", err)
	}
	return nil
}

// AppID is the id of the app that the bot botID belongs to, and the bot's name,
// as bots.info answers them. api is the bot token's client.
func (s Slack) AppID(ctx context.Context, api *slack.Client, botID string) (id, name string, err error) {
	if botID == "" {
		return "", "", errors.New("bots.info: no bot id to ask about")
	}
	bot, err := api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: botID})
	if err != nil {
		return "", "", fmt.Errorf("bots.info: %w", err)
	}
	return bot.AppID, bot.Name, nil
}

// Result is what checking one token found. It holds nothing of the token.
type Result struct {
	OK        bool
	Bot       string // the bot's user name; for a bot token that works
	Workspace string // for a bot token that works
	BotID     string // for a bot token that works
	AppID     string // empty unless bots.info said
	AppName   string // empty unless bots.info said
	Fix       string // what to do about it; empty when OK
}

// Check asks slack about one token. kind is Bot or App. A token with the wrong
// prefix is refused without asking.
func (s Slack) Check(ctx context.Context, kind, token string) Result {
	want, other := botPrefix, appPrefix
	if kind == App {
		want, other = appPrefix, botPrefix
	}
	if !strings.HasPrefix(token, want) {
		return Result{Fix: Fix(kind, prefixError{other: strings.HasPrefix(token, other)})}
	}
	if kind == App {
		if err := s.OpenSocket(ctx, token); err != nil {
			return Result{Fix: Fix(kind, err)}
		}
		return Result{OK: true}
	}
	api, self, err := s.AuthTest(ctx, token)
	if err != nil {
		return Result{Fix: Fix(kind, err)}
	}
	found := Result{OK: true, Bot: self.User, Workspace: self.Team, BotID: self.BotID}
	// The token works either way; without an answer there is just no app to name.
	if id, name, err := s.AppID(ctx, api, self.BotID); err == nil {
		found.AppID, found.AppName = id, name
	}
	return found
}

// Mask is a token as it may be shown: its prefix if it has a known one, dots and
// its last 3 characters. One too short to hide much shows no end, and no token at
// all shows as nothing.
func Mask(token string) string {
	if token == "" {
		return ""
	}
	prefix := ""
	for _, p := range []string{botPrefix, appPrefix} {
		if strings.HasPrefix(token, p) {
			prefix = p
		}
	}
	runes := []rune(token)
	if len(runes) < len(prefix)+6 {
		return prefix + dots
	}
	return prefix + dots + string(runes[len(runes)-3:])
}

// prefixError is a token that doesn't start as its kind does.
type prefixError struct {
	other bool // it starts as the other kind does
}

func (prefixError) Error() string { return "wrong token prefix" }

// Fix is what to tell a person about a token of kind that didn't pass with err, in
// plain words: never slack's error code. An error that isn't slack's own answer
// means slack couldn't be reached.
func Fix(kind string, err error) string {
	var prefix prefixError
	if errors.As(err, &prefix) {
		switch {
		case kind == App && prefix.other:
			return "that's the bot token, this box wants xapp-"
		case kind == App:
			return "an app token starts xapp-: copy the one under app-level tokens"
		case prefix.other:
			return "that's the app token, this box wants xoxb-"
		}
		return "a bot token starts xoxb-: copy the bot user oauth token under install app"
	}
	var answer slack.SlackErrorResponse
	if !errors.As(err, &answer) {
		return "couldn't reach slack: check this laptop is online, then paste it again"
	}
	switch answer.Err {
	case "invalid_auth", "not_authed", "token_revoked", "account_inactive":
		return "slack doesn't know this token: copy it again"
	case "not_allowed_token_type":
		if kind == App {
			return "slack won't take this kind of token in this box: " +
				"copy the one under basic information, app-level tokens"
		}
		return "slack won't take this kind of token in this box: " +
			"copy the bot user oauth token under install app"
	case "missing_scope":
		if kind == App {
			return "slack refused it: the scope is missing. " +
				"generate a new one and tick connections:write before you press generate."
		}
	}
	return "slack refused it: copy it again, or make a new one"
}
