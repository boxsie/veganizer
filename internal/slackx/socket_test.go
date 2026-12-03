package slackx

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
)

const helloFrame = `{"type":"hello","num_connections":1,"connection_info":{"app_id":"ASELF"}}`

func messageFrame(envID, text, botID string) string {
	ev := map[string]any{"type": "message", "channel": "G1", "user": "U1", "text": text, "ts": "1.0"}
	if botID != "" {
		ev["bot_id"] = botID
	}
	b, _ := json.Marshal(map[string]any{
		"type":        "events_api",
		"envelope_id": envID,
		"payload": map[string]any{
			"type":       "event_callback",
			"api_app_id": "ASELF",
			"event":      ev,
		},
	})
	return string(b)
}

// fake is a fake slack: web api plus a socket mode websocket.
type fake struct {
	srv    *httptest.Server
	opens  atomic.Int32
	conns  atomic.Int32
	script func(n int, c *websocket.Conn)

	mu     sync.Mutex
	acks   map[string]chan struct{}
	refuse map[string]string // method to the error it answers
}

// set makes method answer the error code, or work again if code is empty.
func (f *fake) set(method, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[method] = code
}

// refused answers with method's error, if it is to answer one.
func (f *fake) refused(w http.ResponseWriter, method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	code := f.refuse[method]
	if code != "" {
		_, _ = w.Write([]byte(`{"ok":false,"error":"` + code + `"}`))
	}
	return code != ""
}

func newFake(t *testing.T, script func(n int, c *websocket.Conn)) *fake {
	t.Helper()
	f := &fake{script: script, acks: map[string]chan struct{}{}, refuse: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth.test", func(w http.ResponseWriter, r *http.Request) {
		if f.refused(w, "auth.test") {
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"user":"seatbot","user_id":"UBOT","bot_id":"BSELF","team_id":"TSELF"}`))
	})
	mux.HandleFunc("/apps.connections.open", func(w http.ResponseWriter, r *http.Request) {
		f.opens.Add(1)
		if f.refused(w, "apps.connections.open") {
			return
		}
		u := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws"
		_, _ = w.Write([]byte(`{"ok":true,"url":"` + u + `"}`))
	})
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		n := int(f.conns.Add(1))
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				_, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				var fr struct {
					EnvelopeID string `json:"envelope_id"`
				}
				if json.Unmarshal(msg, &fr) == nil && fr.EnvelopeID != "" {
					f.markAcked(fr.EnvelopeID)
				}
			}
		}()
		f.script(n, c)
		<-readerDone
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) ackChan(id string) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.acks[id]
	if !ok {
		ch = make(chan struct{})
		f.acks[id] = ch
	}
	return ch
}

func (f *fake) markAcked(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.acks[id]
	if !ok {
		ch = make(chan struct{})
		f.acks[id] = ch
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type seenEvent struct {
	text       string
	ackedFirst bool
}

type recHandler struct {
	gate <-chan struct{} // if set, the handler waits up to 2s for it
	seen chan seenEvent
}

func (h *recHandler) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	m, ok := evt.InnerEvent.Data.(*slackevents.MessageEvent)
	if !ok {
		return
	}
	s := seenEvent{text: m.Text, ackedFirst: true}
	if h.gate != nil {
		select {
		case <-h.gate:
		case <-time.After(2 * time.Second):
			s.ackedFirst = false
		}
	}
	h.seen <- s
}

func (h *recHandler) Interactive(context.Context, slack.InteractionCallback) {}

func start(t *testing.T, f *fake, h Handler) *syncBuf {
	t.Helper()
	return startWith(t, f, h, nil)
}

// startWith is start with Run reporting to onState.
func startWith(t *testing.T, f *fake, h Handler, onState func(State)) *syncBuf {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	logs := &syncBuf{}
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			BotToken: "xoxb-test",
			AppToken: "xapp-test",
			APIURL:   f.srv.URL + "/",
			Handler:  h,
			Logger:   log.New(logs, "", 0),
			OnState:  onState,
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("Run returned nil, want ctx error")
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Run did not return after cancel")
		}
	})
	return logs
}

func waitSeen(t *testing.T, h *recHandler) seenEvent {
	t.Helper()
	select {
	case s := <-h.seen:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("handler never saw an event")
		return seenEvent{}
	}
}

func TestAckArrivesBeforeHandler(t *testing.T) {
	f := newFake(t, func(n int, c *websocket.Conn) {
		_ = c.WriteMessage(websocket.TextMessage, []byte(helloFrame))
		_ = c.WriteMessage(websocket.TextMessage, []byte(messageFrame("env-1", "hi", "")))
	})
	h := &recHandler{gate: f.ackChan("env-1"), seen: make(chan seenEvent, 8)}
	logs := start(t, f, h)
	s := waitSeen(t, h)
	if s.text != "hi" {
		t.Fatalf("text = %q", s.text)
	}
	if !s.ackedFirst {
		t.Fatal("handler ran but the server never saw the ack for env-1")
	}
	if !strings.Contains(logs.String(), "connected") {
		t.Fatalf("no connected line in log: %q", logs.String())
	}
}

func TestRefreshReconnects(t *testing.T) {
	secondHello := make(chan struct{})
	f := newFake(t, func(n int, c *websocket.Conn) {
		_ = c.WriteMessage(websocket.TextMessage, []byte(helloFrame))
		switch n {
		case 1:
			_ = c.WriteMessage(websocket.TextMessage, []byte(messageFrame("env-1", "hi", "")))
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"disconnect","reason":"refresh_requested"}`))
		case 2:
			close(secondHello)
		}
	})
	h := &recHandler{seen: make(chan seenEvent, 8)}
	logs := start(t, f, h)
	select {
	case <-secondHello:
	case <-time.After(15 * time.Second):
		t.Fatal("second socket never reached hello")
	}
	if got := f.opens.Load(); got < 2 {
		t.Fatalf("apps.connections.open called %d times, want >= 2", got)
	}
	// the client side logs one connected line per socket
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(logs.String(), "connected") < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := strings.Count(logs.String(), "connected"); n < 2 {
		t.Fatalf("connected logged %d times, want 2: %q", n, logs.String())
	}
}

func TestOwnBotMessageDropped(t *testing.T) {
	f := newFake(t, func(n int, c *websocket.Conn) {
		_ = c.WriteMessage(websocket.TextMessage, []byte(helloFrame))
		_ = c.WriteMessage(websocket.TextMessage, []byte(messageFrame("env-own", "own", "BSELF")))
		_ = c.WriteMessage(websocket.TextMessage, []byte(messageFrame("env-other", "other", "BOTHER")))
	})
	h := &recHandler{seen: make(chan seenEvent, 8)}
	start(t, f, h)
	s := waitSeen(t, h)
	if s.text != "other" {
		t.Fatalf("first handled event = %q, want other", s.text)
	}
	for _, id := range []string{"env-own", "env-other"} {
		select {
		case <-f.ackChan(id):
		case <-time.After(5 * time.Second):
			t.Fatalf("%s was never acked", id)
		}
	}
	select {
	case s := <-h.seen:
		t.Fatalf("unexpected extra event %q", s.text)
	case <-time.After(200 * time.Millisecond):
	}
}

// A refused token or an unreachable slack counts as down, each failure raising the
// count from the same since time, and a hello afterwards as up with both reset.
func TestStateDownAndBackUp(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fails         map[string]string // method to the error it answers while down
		refused, said string
		botID         string // known while down
	}{
		{name: "bot token refused", fails: map[string]string{"auth.test": "invalid_auth"},
			refused: "bot", said: "invalid_auth"},
		{name: "bot token revoked", fails: map[string]string{"auth.test": "token_revoked"},
			refused: "bot", said: "token_revoked"},
		{name: "both tokens refused", fails: map[string]string{
			"auth.test": "account_inactive", "apps.connections.open": "invalid_auth",
		}, refused: "both", said: "account_inactive"},
		{name: "app token refused", fails: map[string]string{"apps.connections.open": "invalid_auth"},
			refused: "app", said: "invalid_auth", botID: "BSELF"},
		{name: "auth.test fails otherwise", fails: map[string]string{"auth.test": "ratelimited"}},
		// socketmode retries this one itself and sends connection_error events
		{name: "connection error", fails: map[string]string{"apps.connections.open": "internal_error"},
			botID: "BSELF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, func(_ int, c *websocket.Conn) {
				_ = c.WriteMessage(websocket.TextMessage, []byte(helloFrame))
			})
			for method, code := range tc.fails {
				f.set(method, code)
			}
			states := make(chan State, 100)
			startWith(t, f, &recHandler{seen: make(chan seenEvent, 8)}, func(s State) {
				select {
				case states <- s:
				default:
				}
			})
			next := func() State {
				t.Helper()
				select {
				case s := <-states:
					return s
				case <-time.After(15 * time.Second):
					t.Fatal("no state")
					return State{}
				}
			}

			first := next()
			if first.Connected || first.Retries != 1 || first.Since.IsZero() || first.Refused != tc.refused ||
				first.Said != tc.said || first.BotID != tc.botID || first.AppID != "" {
				t.Fatalf("first = %+v", first)
			}
			second := next()
			if second.Connected || second.Retries != 2 || !second.Since.Equal(first.Since) ||
				second.Refused != tc.refused {
				t.Fatalf("second = %+v after %+v", second, first)
			}

			for method := range tc.fails {
				f.set(method, "")
			}
			up := next()
			for !up.Connected {
				up = next()
			}
			want := State{Connected: true, BotID: "BSELF", BotUser: "seatbot", TeamID: "TSELF", AppID: "ASELF"}
			if up != want {
				t.Errorf("up = %+v, want %+v", up, want)
			}
		})
	}
}

func TestNextBackoff(t *testing.T) {
	d := minBackoff
	var seq []time.Duration
	for i := 0; i < 8; i++ {
		seq = append(seq, d)
		d = nextBackoff(d)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	for i := range want {
		if seq[i] != want[i]*time.Second {
			t.Fatalf("seq[%d] = %v", i, seq[i])
		}
	}
}
