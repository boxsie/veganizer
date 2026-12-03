package home

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/slack-go/slack"
)

// publishGap is the least time between two publishes.
const publishGap = 500 * time.Millisecond

// ViewAPI is the part of the slack client that publishes the tab.
type ViewAPI interface {
	PublishViewContext(ctx context.Context, req slack.PublishViewContextRequest) (*slack.ViewResponse, error)
}

// Clock lets tests control the publisher's timing.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func())
}

// SystemClock is the wall clock.
type SystemClock struct{}

// Now returns the current time.
func (SystemClock) Now() time.Time { return time.Now() }

// AfterFunc runs f on its own goroutine after d.
func (SystemClock) AfterFunc(d time.Duration, f func()) { time.AfterFunc(d, f) }

// Publisher publishes the owner's home tab, at most once per publishGap. The
// view is rendered when it is sent, so the last state wins. Set the exported
// fields before the first call.
type Publisher struct {
	API    ViewAPI
	UserID string // the only user published to
	Render func() slack.HomeTabViewRequest
	Clock  Clock
	Log    *log.Logger // optional

	mu    sync.Mutex
	armed bool      // a timer is pending
	last  time.Time // when the latest publish started

	sendMu sync.Mutex // one publish at a time
	hash   string     // of the published view; guarded by sendMu
}

// Changed asks for a publish publishGap from now. Further calls before it fires
// are covered by it.
func (p *Publisher) Changed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.armed {
		return
	}
	p.armed = true
	p.Clock.AfterFunc(publishGap, p.fire)
}

// Now publishes at once, or as soon as publishGap allows.
func (p *Publisher) Now(ctx context.Context) {
	p.mu.Lock()
	now := p.Clock.Now()
	if wait := p.wait(now); wait > 0 {
		if !p.armed {
			p.armed = true
			p.Clock.AfterFunc(wait, p.fire)
		}
		p.mu.Unlock()
		return
	}
	p.last = now
	p.mu.Unlock()
	p.send(ctx)
}

// wait is how long until the next publish may start. p.mu must be held.
func (p *Publisher) wait(now time.Time) time.Duration {
	if p.last.IsZero() {
		return 0
	}
	return p.last.Add(publishGap).Sub(now)
}

func (p *Publisher) fire() {
	p.mu.Lock()
	now := p.Clock.Now()
	// Now may have published since the timer was set.
	if wait := p.wait(now); wait > 0 {
		p.Clock.AfterFunc(wait, p.fire)
		p.mu.Unlock()
		return
	}
	p.armed = false
	p.last = now
	p.mu.Unlock()
	p.send(context.Background())
}

func (p *Publisher) send(ctx context.Context) {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	req := slack.PublishViewContextRequest{UserID: p.UserID, View: p.Render()}
	if p.hash != "" {
		hash := p.hash
		req.Hash = &hash
	}
	resp, err := p.API.PublishViewContext(ctx, req)
	if isHashConflict(err) {
		// Someone else's view is up: render again and overwrite it, once.
		req.View, req.Hash = p.Render(), nil
		resp, err = p.API.PublishViewContext(ctx, req)
	}
	if err != nil {
		p.hash = ""
		if p.Log != nil {
			p.Log.Printf("home: publish: %v", err)
		}
		return
	}
	if resp != nil {
		p.hash = resp.Hash
	}
}

func isHashConflict(err error) bool {
	const code = "hash_conflict"
	var se slack.SlackErrorResponse
	if errors.As(err, &se) && se.Err == code {
		return true
	}
	return err != nil && err.Error() == code
}
