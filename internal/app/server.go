// Package app is the seat's own window: a web server on 127.0.0.1 and the page
// it serves to the browser it opened.
package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"html/template"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"veganizer/internal/seatmcp"
	slackapp "veganizer/slack"
)

const (
	cookieName = "veganizer_seat"

	// heartbeat is how often a quiet event stream says it is still there.
	heartbeat = 15 * time.Second
)

// server answers one running seat's requests.
type server struct {
	key        string // what the browser has to show, first as ?k= and then as the cookie
	port       int
	pid        int
	version    string
	setUp      atomic.Bool            // seat.json is saved
	firstName  atomic.Pointer[string] // the owner's, as saved, for the strip; nil is none
	stop       <-chan struct{}        // closed when the seat is stopping: ends the event streams
	beat       time.Duration          // zero is heartbeat
	bearer     string                 // what the chat's claude has to show on /mcp
	roomBearer string                 // the room's claude's: which one is shown says who asks
	mcp        http.Handler           // answers /mcp; nil is no /mcp
	slackAPI   string                 // slack's web api; empty is the real one, tests set it
	log        *log.Logger            // nil is silent
	setup      setupState             // what setup holds before anything is saved
	demo       bool                   // `seat -demo`: the chat with a canned feed behind it
	feed       *feed                  // what is pushed to every open event stream; nil is nothing
	playing    playing                // the demo's scripts
	chat       *chat                  // the chat with the real claude; nil is none, as in the demo
	kick       chan struct{}          // starts the slack side again; nil is no slack side
	quit       func()                 // ends Run as a signal does; set wherever there is a chat to quit from

	configPath string          // seat.json: what setup and the settings read and save
	machine    Machine         // what setup and the settings ask of this computer
	folders    func() []string // the git folders setup offers
	serving    context.Context // done when the seat is stopping; nil is never
	watches    sync.WaitGroup  // setup's invite watches
}

// health is what GET /api/health answers.
type health struct {
	App string `json:"app"`
	PID int    `json:"pid"`
}

// handler lets in only requests addressed to this machine that come with the
// key. There are two exceptions to the key. /api/health needs none: a second
// launch asks it whether the seat is alive. /mcp is claude's, which has no
// cookie: it needs one of the bearers instead.
func (s *server) handler() http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /{$}", s.index)
	routes.HandleFunc("GET /events", s.events)
	routes.HandleFunc("GET /api/setup", s.getSetup)
	routes.HandleFunc("POST /api/setup", s.postSetup)
	routes.HandleFunc("POST /api/setup/token", s.postToken)
	routes.HandleFunc("GET /api/setup/lists", s.getLists)
	routes.HandleFunc("POST /api/setup/pick", s.postPick)
	routes.HandleFunc("GET /api/setup/project", s.getProject)
	routes.HandleFunc("POST /api/setup/folder", s.postFolder)
	routes.HandleFunc("POST /api/setup/save", s.postSave)
	if s.demo {
		routes.HandleFunc("POST /api/chat/send", s.demoSend)
		routes.HandleFunc("POST /api/chat/allow", s.demoAnswers("allow"))
		routes.HandleFunc("POST /api/chat/always", s.demoAnswers("always"))
		routes.HandleFunc("POST /api/chat/deny", s.demoAnswers("deny"))
		routes.HandleFunc("POST /api/chat/stop", s.demoStopped)
		routes.HandleFunc("POST /api/chat/resume", s.demoRestarted)
		routes.HandleFunc("POST /api/chat/fresh", s.demoRestarted)
	}
	if s.chat != nil && !s.demo {
		routes.HandleFunc("POST /api/chat/send", s.chat.postSend)
		routes.HandleFunc("POST /api/chat/allow", s.chat.postAnswer("allow"))
		routes.HandleFunc("POST /api/chat/always", s.chat.postAnswer("always"))
		routes.HandleFunc("POST /api/chat/deny", s.chat.postAnswer("deny"))
		routes.HandleFunc("POST /api/chat/stop", s.chat.postStop)
		routes.HandleFunc("POST /api/chat/check", s.chat.postCheck)
		routes.HandleFunc("POST /api/chat/folder", s.chat.postFolder)
		routes.HandleFunc("POST /api/chat/resume", s.chat.postResume)
		routes.HandleFunc("POST /api/chat/fresh", s.chat.postFresh)
		routes.HandleFunc("POST /api/teammate/accept", s.chat.postAccept)
		routes.HandleFunc("GET /api/settings", s.getSettings)
		routes.HandleFunc("POST /api/settings/check", s.postSettingsCheck)
		routes.HandleFunc("POST /api/settings/rule", s.postSettingsRule)
		routes.HandleFunc("POST /api/settings/room", s.postSettingsRoom)
		routes.HandleFunc("POST /api/quit", s.postQuit)
		routes.HandleFunc("GET /setup", s.getSetupAgain)
		routes.HandleFunc("POST /api/setup/reopen", s.postReopen)
	}

	port := strconv.Itoa(s.port)
	hosts := []string{"127.0.0.1:" + port, "localhost:" + port}
	origins := []string{"http://" + hosts[0], "http://" + hosts[1]}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// any other name that resolves here is dns rebinding
		if !slices.Contains(hosts, r.Host) {
			http.Error(w, "wrong host", http.StatusMisdirectedRequest)
			return
		}
		if sent := r.Header.Values("Origin"); r.Method == http.MethodPost && len(sent) > 0 &&
			!slices.Contains(origins, sent[0]) {
			http.Error(w, "foreign origin", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/mcp" {
			s.serveMCP(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/health" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(health{App: "veganizer", PID: s.pid}) // the asker has gone
			return
		}
		if query := r.URL.Query(); query.Has("k") {
			if !s.isKey(query.Get("k")) {
				http.Error(w, "wrong key", http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name:     cookieName,
				Value:    s.key,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
			// leave the key out of the address bar and the history
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie(cookieName); err != nil || !s.isKey(c.Value) {
			http.Error(w, "open veganizer again to get in", http.StatusForbidden)
			return
		}
		routes.ServeHTTP(w, r)
	})
}

func (s *server) isKey(got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.key)) == 1
}

// serveMCP hands a request that shows one of the bearers to the MCP handler,
// which learns from that bearer alone who is asking.
func (s *server) serveMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcp == nil {
		http.NotFound(w, r)
		return
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.identity(got) == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "wrong bearer", http.StatusUnauthorized)
		return
	}
	seatmcp.Identified(s.mcp, s.identity).ServeHTTP(w, r)
}

// identity is whom bearer stands for, as seatmcp names them; empty is nobody. A
// bearer the seat hasn't made matches nothing.
func (s *server) identity(bearer string) string {
	is := func(want string) bool {
		return want != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(want)) == 1
	}
	room, user := is(s.roomBearer), is(s.bearer)
	switch {
	case room:
		return seatmcp.IdentityRoom
	case user:
		return seatmcp.IdentityUser
	}
	return ""
}

func (s *server) index(w http.ResponseWriter, _ *http.Request) {
	s.render(w, s.setUp.Load() || s.demo)
}

// render writes the page: the strip and the chat if setUp, else the setup
// screens.
func (s *server) render(w http.ResponseWriter, setUp bool) {
	var doc bytes.Buffer
	data := pageData{
		SetUp:    setUp,
		Demo:     s.demo,
		Version:  s.version,
		SlackURL: template.URL(slackapp.NewAppURL(slackapp.Manifest)),
	}
	if name := s.firstName.Load(); name != nil {
		data.Name = *name
	}
	if err := page.Execute(&doc, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(doc.Bytes()) // the browser has gone
}

// events is the page's server-sent event stream. It says hello, then sends what
// is published to the feed and otherwise only keeps the connection open. The
// demo's stream opens with its opening events. Once set up, the chat's opens with
// how claude is and the folder's history, and starts claude if none is live,
// unless a session ended and its card is still to be answered. A tab closing ends
// its stream and nothing else.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "this connection can't stream", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	var pushed chan Event // nil never delivers
	var opening string    // the chat's
	chatting := s.chat != nil && !s.demo && s.setUp.Load()
	// before hello, so that nothing published after it is missed
	switch {
	case chatting:
		// the chat subscribes as it reads its history, so that no event is both in
		// that and sent after it
		opening, pushed = s.chat.opening()
	case s.feed != nil:
		pushed = s.feed.subscribe()
	}
	if pushed != nil {
		defer s.feed.unsubscribe(pushed)
	}
	tick := time.NewTicker(cmp.Or(s.beat, heartbeat))
	defer tick.Stop()
	message := "event: hello\ndata: {}\n\n"
	switch {
	case s.demo:
		for _, st := range demoOpening(s.version) {
			message += st.ev.frame()
		}
	case chatting:
		message += opening
		s.chat.open() // after subscribe: what it publishes is sent too
	}
	for {
		if _, err := io.WriteString(w, message); err != nil {
			return
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-s.stop:
			return
		case <-tick.C:
			message = ": ping\n\n"
		case ev := <-pushed:
			message = ev.frame()
		}
	}
}
