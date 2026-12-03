package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// historyCap is how many of a folder's events are kept, and shown.
const historyCap = 500

// loggedKinds are the events that make up a folder's history. claude_delta isn't
// one: claude_text says it all again. Nor are status and trouble, which say how
// things are now, or history itself.
var loggedKinds = []string{
	KindUserMsg, KindClaudeText, KindToolStart, KindToolEnd, KindAsk, KindAskDone, KindRoomQ,
	KindDraft, KindTurnEnd,
}

// chatLog is the history of each folder's chat: the events the page got, one
// Logged to a line, in a file of the folder's own. It is only ever shown to the
// page: none of it goes back to claude. It is safe for concurrent use.
type chatLog struct {
	dir string // where the files are

	mu     sync.Mutex
	folder string   // whose events are held; empty is none
	events []Logged // the last historyCap of them
	stale  bool     // the file holds other than events: the next add rewrites it
}

// newChatLog is the history kept in dir, which is made once there is something to
// keep.
func newChatLog(dir string) *chatLog { return &chatLog{dir: dir} }

// path is the file of folder's history.
func (l *chatLog) path(folder string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(folder)))
	return filepath.Join(l.dir, hex.EncodeToString(sum[:])+".jsonl")
}

// load reads folder's history from its file, oldest first. A line that can't be
// read is passed over. It is never nil.
func (l *chatLog) load(folder string) ([]Logged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.read(filepath.Clean(folder)); err != nil {
		return []Logged{}, err
	}
	return append([]Logged{}, l.events...), nil
}

// add puts an event at the end of folder's history.
func (l *chatLog) add(folder, kind string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	event := Logged{Kind: kind, Data: raw}
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	folder = filepath.Clean(folder)
	if l.folder != folder {
		if err := l.read(folder); err != nil {
			return err
		}
	}
	l.events = append(l.events, event)
	l.trim()
	err = os.MkdirAll(l.dir, 0o700)
	switch {
	case err != nil:
	case l.stale:
		err = l.rewrite()
	default:
		err = appendLine(l.path(folder), line)
	}
	l.stale = err != nil
	return err
}

// read holds folder's events, as its file has them. A missing file has none. l.mu
// is held.
func (l *chatLog) read(folder string) error {
	l.folder, l.events, l.stale = "", nil, false
	data, err := os.ReadFile(l.path(folder))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for line := range bytes.Lines(data) {
		var event Logged
		if json.Unmarshal(line, &event) != nil || event.Kind == "" || len(event.Data) == 0 {
			l.stale = true
			continue
		}
		l.events = append(l.events, event)
	}
	// a line cut short, by a seat that was killed say, would run into the next one
	if len(data) > 0 && data[len(data)-1] != '\n' {
		l.stale = true
	}
	l.trim()
	l.folder = folder
	return nil
}

// trim drops all but the last historyCap events. l.mu is held.
func (l *chatLog) trim() {
	if over := len(l.events) - historyCap; over > 0 {
		l.events = slices.Delete(l.events, 0, over)
		l.stale = true
	}
}

// rewrite replaces the file with the events held. l.mu is held.
func (l *chatLog) rewrite() error {
	var file bytes.Buffer
	encoder := json.NewEncoder(&file) // a line each
	for _, event := range l.events {
		if err := encoder.Encode(event); err != nil {
			return err
		}
	}
	return writePrivate(l.path(l.folder), file.Bytes())
}

// appendLine adds line to the end of the file at path, which is readable by this
// user only if this makes it.
func appendLine(path string, line []byte) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}
