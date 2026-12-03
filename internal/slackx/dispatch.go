// Package slackx wraps slack-go socketmode: ack first, drop our own events,
// reconnect with backoff.
package slackx

import (
	"context"
	"encoding/json"
	"log"
	"sync"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

// Handler receives events after they were acked and filtered.
type Handler interface {
	EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent)
	Interactive(ctx context.Context, cb slack.InteractionCallback)
}

// Self holds our own ids, used to drop events we caused.
type Self struct {
	BotID, AppID string
}

type dispatcher struct {
	client  *socketmode.Client
	handler Handler
	log     *log.Logger
	onHello func(appID string)
	onDown  func() // an attempt to connect failed; socketmode tries again

	mu   sync.Mutex
	self Self
}

func (d *dispatcher) setBotID(id string) {
	d.mu.Lock()
	d.self.BotID = id
	d.mu.Unlock()
}

func (d *dispatcher) setAppID(id string) {
	d.mu.Lock()
	d.self.AppID = id
	d.mu.Unlock()
}

func (d *dispatcher) getSelf() Self {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.self
}

// run reads client.Events until ctx is done.
func (d *dispatcher) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case evt := <-d.client.Events:
			if ctx.Err() != nil {
				return
			}
			d.handle(ctx, evt)
		}
	}
}

func (d *dispatcher) handle(ctx context.Context, evt socketmode.Event) {
	switch evt.Type {
	case socketmode.EventTypeConnected:
		d.log.Printf("connected")
	case socketmode.EventTypeHello:
		if evt.Request != nil && evt.Request.ConnectionInfo.AppID != "" {
			d.setAppID(evt.Request.ConnectionInfo.AppID)
		}
		if d.onHello != nil {
			d.onHello(d.getSelf().AppID)
		}
	case socketmode.EventTypeConnectionError:
		if d.onDown != nil {
			d.onDown()
		}
	case socketmode.EventTypeEventsAPI:
		if evt.Request == nil {
			return
		}
		d.ack(ctx, *evt.Request)
		if d.isOwn(evt.Request.Payload) {
			return
		}
		if e, ok := evt.Data.(slackevents.EventsAPIEvent); ok {
			d.handler.EventsAPI(ctx, e)
		}
	case socketmode.EventTypeInteractive:
		if evt.Request == nil {
			return
		}
		d.ack(ctx, *evt.Request)
		if cb, ok := evt.Data.(slack.InteractionCallback); ok {
			d.handler.Interactive(ctx, cb)
		}
	}
}

// ack acknowledges req. Run waits for the dispatcher, so an ack that nothing is
// left to send gives up with ctx.
func (d *dispatcher) ack(ctx context.Context, req socketmode.Request) {
	if err := d.client.AckCtx(ctx, req.EnvelopeID, nil); err != nil {
		d.log.Printf("ack %s: %v", req.EnvelopeID, err)
	}
}

// isOwn reports whether the raw events_api payload was caused by our own bot.
// Raw json is used because slackevents.MessageEvent has no app_id field.
func (d *dispatcher) isOwn(payload json.RawMessage) bool {
	var p struct {
		APIAppID string `json:"api_app_id"`
		Event    struct {
			BotID string `json:"bot_id"`
			AppID string `json:"app_id"`
		} `json:"event"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return false
	}
	self := d.getSelf()
	if p.Event.BotID != "" && p.Event.BotID == self.BotID {
		return true
	}
	if p.Event.AppID != "" && (p.Event.AppID == self.AppID || p.Event.AppID == p.APIAppID) {
		return true
	}
	return false
}
