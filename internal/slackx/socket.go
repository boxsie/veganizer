package slackx

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

const (
	minBackoff = time.Second
	maxBackoff = 60 * time.Second
)

// Options configures Run.
type Options struct {
	BotToken, AppToken string
	APIURL             string // tests only
	Handler            Handler
	Logger             *log.Logger // stderr default
	// OnState, if set, hears how the connection is each time an attempt fails or
	// it comes up. It is called one call at a time, in order, from Run's
	// goroutine or the one that dispatches events, which waits for it.
	OnState func(State)
}

// State is how the connection to slack is.
type State struct {
	Connected bool
	Retries   int       // failures since it was last up
	Since     time.Time // the first of them; zero while up
	// Refused is the token slack turned away, "bot", "app" or "both", and Said
	// slack's code for it; both are empty when the failure is anything else.
	Refused, Said string
	// who the bot token is, once auth.test has said
	BotID, BotUser, TeamID string
	AppID                  string // from hello
}

// tracker keeps the State and reports each change of it.
type tracker struct {
	report func(State) // nil hears nothing

	mu    sync.Mutex
	state State
}

// identified keeps what auth.test said of the bot, for the reports that follow.
func (t *tracker) identified(botID, botUser, teamID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state.BotID, t.state.BotUser, t.state.TeamID = botID, botUser, teamID
}

// down counts one failure; refused and said are empty unless a token was refused.
func (t *tracker) down(refused, said string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.Retries == 0 {
		t.state.Since = time.Now()
	}
	t.state.Retries++
	t.state.Connected = false
	t.state.Refused, t.state.Said = refused, said
	t.tell()
}

// up says the connection is there, as the app appID.
func (t *tracker) up(appID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state.Connected = true
	t.state.Retries, t.state.Since = 0, time.Time{}
	t.state.Refused, t.state.Said = "", ""
	t.state.AppID = appID
	t.tell()
}

// tell reports the state. t.mu is held, which keeps the reports in order.
func (t *tracker) tell() {
	if t.report != nil {
		t.report(t.state)
	}
}

// refusals are the codes slack turns a token away with.
var refusals = []string{"invalid_auth", "not_authed", "token_revoked", "account_inactive"}

// refusalOf is slack's code if err is its answer that a token is no good, and
// empty for anything else.
func refusalOf(err error) string {
	var answer slack.SlackErrorResponse
	if errors.As(err, &answer) && slices.Contains(refusals, answer.Err) {
		return answer.Err
	}
	return ""
}

// nextBackoff doubles d, capped at maxBackoff.
func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

// Run connects to slack socket mode and dispatches events until ctx is
// cancelled. Only ctx cancel ends it. No handler is running, and OnState is not
// called again, once it has returned.
func Run(ctx context.Context, opts Options) error {
	logger := opts.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	apiOpts := []slack.Option{slack.OptionAppLevelToken(opts.AppToken)}
	if opts.APIURL != "" {
		apiOpts = append(apiOpts, slack.OptionAPIURL(opts.APIURL))
	}
	api := slack.New(opts.BotToken, apiOpts...)
	client := socketmode.New(api)
	track := &tracker{report: opts.OnState}

	var (
		backoff = minBackoff
		// hello (dispatcher goroutine) signals through resetCh; backoff
		// itself is only touched by this goroutine.
		resetCh = make(chan struct{}, 1)
	)
	d := &dispatcher{
		client:  client,
		handler: opts.Handler,
		log:     logger,
		onHello: func(appID string) {
			select {
			case resetCh <- struct{}{}:
			default:
			}
			track.up(appID)
		},
		onDown: func() { track.down("", "") },
	}
	drainReset := func() {
		select {
		case <-resetCh:
			backoff = minBackoff
		default:
		}
	}
	wait := func() error {
		drainReset()
		logger.Printf("retrying in %s", backoff)
		t := time.NewTimer(backoff)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		backoff = nextBackoff(backoff)
		return nil
	}
	// authFailed reports a failed auth.test. One that refused the bot token says
	// nothing about the app token, so that is asked about too.
	authFailed := func(err error) {
		said, refused := refusalOf(err), ""
		if said != "" {
			refused = "bot"
			if _, _, err := api.StartSocketModeContext(ctx); refusalOf(err) != "" {
				refused = "both"
			}
		}
		if ctx.Err() == nil {
			track.down(refused, said)
		}
	}

	for {
		resp, err := api.AuthTestContext(ctx)
		if err == nil {
			d.setBotID(resp.BotID)
			track.identified(resp.BotID, resp.User, resp.TeamID)
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logger.Printf("auth.test: %v", err)
		if opts.OnState != nil {
			authFailed(err)
		}
		if err := wait(); err != nil {
			return err
		}
	}

	var dispatching sync.WaitGroup
	dispatching.Go(func() { d.run(ctx) })
	defer dispatching.Wait() // every return from here on is after ctx is done

	for {
		err := client.RunContext(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logger.Printf("socket mode: %v", err)
		// socketmode gives up with slack's bare code when it refuses the app token
		if err != nil && slices.Contains(refusals, err.Error()) {
			track.down("app", err.Error())
		} else {
			track.down("", "")
		}
		if err := wait(); err != nil {
			return err
		}
	}
}
