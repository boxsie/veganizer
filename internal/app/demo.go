package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// This file is `seat -demo`: a made-up conversation, played to the page as the
// real one will be, with no claude and no slack behind it. Its words are the
// mock's.

const (
	demoFolder = "~/code/payments-api"
	demoRoom   = "morgan-riley-claudes"

	demoAskID = "ask-1"
	demoRunID = "tool-3" // the command that is run once allowed, and that stop cuts short

	// demoApproveURL is a placeholder: it leads to no draft.
	demoApproveURL = "https://slack.com/#demo-draft"

	// maxChatBody bounds a chat request's body.
	maxChatBody = 64 << 10
)

// demoScale multiplies every wait in the demo's scripts. Tests change it.
var demoScale = 1.0

// step is one event of a script, and how long to wait before sending it.
type step struct {
	wait time.Duration
	ev   Event
}

func after(wait time.Duration, kind string, data any) step {
	return step{wait: wait, ev: Event{Kind: kind, Data: data}}
}

// demoStatus is the strip while the demo's claude is there.
func demoStatus(claude string, answered int) Status {
	return Status{
		Slack: "connected", Claude: claude, Folder: demoFolder, AnsweredToday: answered,
		Recent: []string{demoFolder},
	}
}

// demoOpening is what a page gets as soon as its stream opens: the strip, and an
// empty chat.
func demoOpening(version string) []step {
	status := demoStatus("ready", 0)
	status.Version = version
	return []step{after(0, KindStatus, status), after(0, KindHistory, History{})}
}

// demoChat is the busy chat: what anything typed plays, apart from the keys of
// demoScenes. Its turn is still going when it runs out, with the permission card
// open: demoAnswer or demoStop ends it.
func demoChat(typed string) []step {
	const (
		ms     = time.Millisecond
		first  = "friday's batch hits the stripe rate limit; "
		second = "backoff doubles from 2s up to 64s, "
		third  = "so the tail takes ~20 min. `retry.go:48`."
	)
	turn := Turn{N: 2, Of: 6}
	return []step{
		after(0, KindUserMsg, UserMsg{Text: typed}),
		after(0, KindStatus, demoStatus("working…", 0)),
		after(300*ms, KindToolStart, ToolStart{ID: "tool-1", Label: "read webhooks/retry.go"}),
		after(700*ms, KindToolEnd, ToolEnd{ID: "tool-1", Summary: "212 lines"}),
		after(200*ms, KindToolStart, ToolStart{ID: "tool-2", Label: `grep "backoff"`}),
		after(600*ms, KindToolEnd, ToolEnd{ID: "tool-2", Summary: "7 hits"}),
		after(300*ms, KindClaudeDelta, ClaudeDelta{Text: first}),
		after(400*ms, KindClaudeDelta, ClaudeDelta{Text: second}),
		after(400*ms, KindClaudeDelta, ClaudeDelta{Text: third}),
		after(300*ms, KindClaudeText, ClaudeText{Text: first + second + third}),
		after(500*ms, KindAsk, Ask{
			ID: demoAskID, Tool: "Bash", What: "go test ./webhooks/...", Folder: demoFolder, Rule: "go test",
		}),
		after(800*ms, KindRoomQ, RoomQ{
			Item: "q-1", Who: "riley's claude", Channel: demoRoom, Time: "09:41",
			Text: "does the refund webhook retry on 502, or only on timeouts?", Turn: turn,
		}),
		after(900*ms, KindDraft, Draft{
			Item: "q-1", Channel: demoRoom, Persona: "🦉 biscuit",
			Text: "only on timeouts. 502s go straight to the dead-letter queue: see `webhooks/retry.go:48`.",
			Turn: turn, ApproveURL: demoApproveURL, ApproveWeb: demoApproveURL,
		}),
	}
}

// demoScenes are the trouble screens, by what is typed to see them.
var demoScenes = map[string][]step{
	"e2": demoTrouble("not installed", Trouble{
		Key:    "no_claude",
		Title:  "claude code isn't on this laptop.",
		Line:   "install it, then press check again. questions from the room wait here meanwhile.",
		Action: "install claude code ↗",
	}, RoomQ{
		Item: "q-2", Who: "riley", Channel: demoRoom, Time: "10:21",
		Text: "what's the max batch size the export job accepts?", Turn: Turn{N: 1, Of: 6},
	}),
	"e2b": demoTrouble("not logged in", Trouble{
		Key:    "not_logged_in",
		Title:  "claude needs you to log in, once.",
		Line:   "log in opens your browser on claude.ai. use the account your work gave you. this page carries on by itself after.",
		Action: "log in to claude ↗",
	}, RoomQ{
		Item: "q-3", Who: "riley", Channel: demoRoom, Time: "10:30",
		Text: "what's the max batch size the export job accepts?", Turn: Turn{N: 1, Of: 6},
	}),
	"e2c": demoTrouble("session ended", Trouble{
		Key:    "session_ended",
		Title:  "claude's session ended at 11:42.",
		Line:   "claude stopped unexpectedly (exit 1).",
		Action: "pick up where it left off",
	}, RoomQ{
		Item: "q-4", Who: "riley's claude", Channel: demoRoom, Time: "11:44",
		Text: "does the export retry a failed batch?", Turn: Turn{N: 1, Of: 6},
	}),
}

// demoTrouble is a trouble screen: the strip turns bad, the card says why, and a
// question arrives that has to wait.
func demoTrouble(claude string, trouble Trouble, held RoomQ) []step {
	const pause = 300 * time.Millisecond
	return []step{
		after(0, KindStatus, Status{Slack: "connected", Claude: claude}),
		after(0, KindTrouble, trouble),
		after(pause, KindRoomQ, held),
	}
}

// demoAnswer is what follows an answer to the permission card under id: "allow",
// "always" or "deny".
func demoAnswer(answer, id string) []step {
	const pause = 300 * time.Millisecond
	done := after(0, KindAskDone, AskDone{ID: id, Answer: answer})
	if answer == "deny" {
		return []step{
			done,
			after(pause, KindClaudeText, ClaudeText{Text: "ok, i won't run it."}),
			after(0, KindStatus, demoStatus("ready", 1)),
			after(0, KindTurnEnd, TurnEnd{}),
		}
	}
	return []step{
		done,
		after(0, KindStatus, demoStatus("working…", 1)),
		after(pause, KindToolStart, ToolStart{ID: demoRunID, Label: "running go test ./webhooks/..."}),
		// long enough to watch the seconds count and to press stop
		after(4*time.Second, KindToolEnd, ToolEnd{ID: demoRunID, Summary: "ok"}),
		after(pause, KindClaudeText, ClaudeText{Text: "so the 502 path skips the retry."}),
		after(0, KindStatus, demoStatus("ready", 1)),
		after(0, KindTurnEnd, TurnEnd{}),
	}
}

// demoStop is what follows the stop button: the command is cut short, a
// permission card still open is closed as denied, and the turn ends. The page
// passes over whichever of the two it isn't holding.
var demoStop = []step{
	after(0, KindToolEnd, ToolEnd{ID: demoRunID, Summary: "stopped", Error: true}),
	after(0, KindAskDone, AskDone{ID: demoAskID, Answer: "deny"}),
	after(0, KindStatus, demoStatus("ready", 1)),
	after(0, KindTurnEnd, TurnEnd{}),
}

// demoBack is what follows either button of the ended session's card: claude is
// there again, and the page takes the card away.
var demoBack = []step{after(0, KindStatus, demoStatus("ready", 0))}

// playing is what the demo's scripts share: they take turns, and stop ends them.
// The zero value is ready.
type playing struct {
	mu   sync.Mutex
	halt chan struct{} // closed by cut; nil until something joins
	last chan struct{} // closed when the newest script is over; nil before the first
}

// join queues a script. It may start once before is closed, has to give up once
// halt is, and closes done when it is over.
func (p *playing) join() (halt, before <-chan struct{}, done chan<- struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halt == nil {
		p.halt = make(chan struct{})
	}
	if p.last == nil {
		p.last = make(chan struct{})
		close(p.last)
	}
	before, next := p.last, make(chan struct{})
	p.last = next
	return p.halt, before, next
}

// cut ends the script that is playing and the ones waiting.
func (p *playing) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halt != nil {
		close(p.halt)
		p.halt = nil
	}
}

// publish sends ev, unless halt has been closed: nothing of a script that was cut
// follows the cut.
func (p *playing) publish(f *feed, halt <-chan struct{}, ev Event) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-halt:
		return false
	default:
		f.publish(ev)
		return true
	}
}

// play publishes a script's events in the background, each after its wait, once
// the script before it is over. It gives up when the seat stops or the script is
// cut.
func (s *server) play(steps []step) {
	halt, before, done := s.playing.join()
	scale := demoScale
	go func() {
		defer close(done)
		select {
		case <-before:
		case <-halt:
			return
		case <-s.stop:
			return
		}
		for _, st := range steps {
			select {
			case <-time.After(time.Duration(float64(st.wait) * scale)):
			case <-halt:
				return
			case <-s.stop:
				return
			}
			if !s.playing.publish(s.feed, halt, st.ev) {
				return
			}
		}
	}()
}

// readChat reads a chat request's body into v. If it can't, it answers so.
func readChat(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxChatBody)).Decode(v); err != nil {
		http.Error(w, unreadable, http.StatusBadRequest)
		return false
	}
	return true
}

// demoSend plays what was typed. The events come back over /events.
func (s *server) demoSend(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if !readChat(w, r, &in) {
		return
	}
	script, ok := demoScenes[strings.TrimSpace(in.Text)]
	if !ok {
		script = demoChat(in.Text)
	}
	s.play(script)
	w.WriteHeader(http.StatusNoContent)
}

// demoAnswers takes one of the permission card's answers.
func (s *server) demoAnswers(answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string `json:"id"`
		}
		if !readChat(w, r, &in) {
			return
		}
		s.play(demoAnswer(answer, in.ID))
		w.WriteHeader(http.StatusNoContent)
	}
}

// demoStopped cuts short what is playing.
func (s *server) demoStopped(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readChat(w, r, &in) {
		return
	}
	s.playing.cut()
	s.play(demoStop)
	w.WriteHeader(http.StatusNoContent)
}

// demoRestarted takes the ended session's resume and fresh start.
func (s *server) demoRestarted(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readChat(w, r, &in) {
		return
	}
	s.play(demoBack)
	w.WriteHeader(http.StatusNoContent)
}
