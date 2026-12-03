package home

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

type fakeTimer struct {
	at time.Time
	f  func()
}

type fakeClock struct {
	now    time.Time
	timers []fakeTimer
}

func newFakeClock() *fakeClock { return &fakeClock{now: clockAt(14, 0)} }

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) AfterFunc(d time.Duration, f func()) {
	c.timers = append(c.timers, fakeTimer{c.now.Add(d), f})
}

// Advance moves time on, running each timer as it falls due.
func (c *fakeClock) Advance(d time.Duration) {
	end := c.now.Add(d)
	for {
		next := -1
		for i, t := range c.timers {
			if !t.at.After(end) && (next < 0 || t.at.Before(c.timers[next].at)) {
				next = i
			}
		}
		if next < 0 {
			break
		}
		t := c.timers[next]
		c.timers = append(c.timers[:next], c.timers[next+1:]...)
		c.now = t.at
		t.f()
	}
	c.now = end
}

// fakeViews records publishes. errs are returned in turn, then nil.
type fakeViews struct {
	reqs []slack.PublishViewContextRequest
	errs []error
}

func (v *fakeViews) PublishViewContext(_ context.Context, req slack.PublishViewContextRequest) (*slack.ViewResponse, error) {
	v.reqs = append(v.reqs, req)
	if len(v.errs) > 0 {
		err := v.errs[0]
		v.errs = v.errs[1:]
		if err != nil {
			return nil, err
		}
	}
	resp := &slack.ViewResponse{}
	resp.Hash = "h" + strconv.Itoa(len(v.reqs))
	return resp, nil
}

type publishRig struct {
	clock   *fakeClock
	views   *fakeViews
	state   int // what Render shows
	renders int
	pub     *Publisher
}

func newPublishRig() *publishRig {
	r := &publishRig{clock: newFakeClock(), views: &fakeViews{}}
	r.pub = &Publisher{API: r.views, UserID: "U0OWNER", Clock: r.clock,
		Render: func() slack.HomeTabViewRequest {
			r.renders++
			return slack.HomeTabViewRequest{Type: slack.VTHomeTab, PrivateMetadata: strconv.Itoa(r.state)}
		}}
	return r
}

func TestDebouncePublishesLastStateOnce(t *testing.T) {
	r := newPublishRig()
	for i := range 10 {
		r.state = i
		r.pub.Changed()
		r.clock.Advance(20 * time.Millisecond)
	}
	if n := len(r.views.reqs); n != 0 {
		t.Fatalf("%d publishes within 200 ms", n)
	}
	r.clock.Advance(500 * time.Millisecond)
	r.clock.Advance(time.Minute)
	if n := len(r.views.reqs); n != 1 {
		t.Fatalf("%d publishes, want 1", n)
	}
	req := r.views.reqs[0]
	if req.UserID != "U0OWNER" || req.View.PrivateMetadata != "9" || req.Hash != nil {
		t.Fatalf("published %+v", req)
	}
}

func TestPublishPassesPreviousHash(t *testing.T) {
	r := newPublishRig()
	r.pub.Now(context.Background())
	r.clock.Advance(time.Second)
	r.pub.Now(context.Background())
	if len(r.views.reqs) != 2 {
		t.Fatalf("%d publishes", len(r.views.reqs))
	}
	if h := r.views.reqs[1].Hash; h == nil || *h != "h1" {
		t.Fatalf("second hash = %v, want h1", h)
	}
}

func TestNowKeepsTheGap(t *testing.T) {
	r := newPublishRig()
	r.pub.Now(context.Background())
	r.state = 1
	r.pub.Now(context.Background())
	r.clock.Advance(499 * time.Millisecond)
	if n := len(r.views.reqs); n != 1 {
		t.Fatalf("%d publishes inside the gap", n)
	}
	r.clock.Advance(time.Millisecond)
	r.clock.Advance(time.Minute)
	if n := len(r.views.reqs); n != 2 || r.views.reqs[1].View.PrivateMetadata != "1" {
		t.Fatalf("publishes = %+v", r.views.reqs)
	}
}

func TestTimerKeepsTheGapAfterNow(t *testing.T) {
	r := newPublishRig()
	r.pub.Changed()
	r.clock.Advance(300 * time.Millisecond)
	r.pub.Now(context.Background())
	r.clock.Advance(200 * time.Millisecond) // the first timer falls due
	if n := len(r.views.reqs); n != 1 {
		t.Fatalf("%d publishes 200 ms apart", n)
	}
	r.clock.Advance(300 * time.Millisecond)
	if n := len(r.views.reqs); n != 2 {
		t.Fatalf("%d publishes, want 2", n)
	}
}

func TestHashConflictRetriesOnce(t *testing.T) {
	conflict := slack.SlackErrorResponse{Err: "hash_conflict"}
	for name, errs := range map[string][]error{
		"once":  {conflict},
		"twice": {conflict, conflict},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPublishRig()
			r.pub.Now(context.Background()) // gets a hash
			r.views.reqs, r.renders, r.views.errs = nil, 0, errs
			r.clock.Advance(time.Second)
			r.pub.Now(context.Background())
			r.clock.Advance(time.Minute)
			if len(r.views.reqs) != 2 || r.renders != 2 {
				t.Fatalf("%d publishes and %d renders, want 2 and 2", len(r.views.reqs), r.renders)
			}
			if r.views.reqs[0].Hash == nil || r.views.reqs[1].Hash != nil {
				t.Fatalf("hashes = %v, %v", r.views.reqs[0].Hash, r.views.reqs[1].Hash)
			}
		})
	}
}
