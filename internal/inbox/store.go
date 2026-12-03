package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
)

// FileName is the state file inside the state dir.
const FileName = "inbox.json"

type fileData struct {
	Items         []Item             `json:"items"`
	Conversations []Conversation     `json:"conversations"`
	Channels      map[string]Channel `json:"channels"`
}

// Options configures an Inbox. Zero values pick the defaults.
type Options struct {
	Clock         Clock
	DefaultBudget int
	Logger        *slog.Logger
}

// New returns an empty inbox that is not tied to a file.
func New(opt Options) *Inbox {
	if opt.Clock == nil {
		opt.Clock = SystemClock{}
	}
	if opt.DefaultBudget <= 0 {
		opt.DefaultBudget = DefaultBudget
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	return &Inbox{
		clock:         opt.Clock,
		defaultBudget: opt.DefaultBudget,
		log:           opt.Logger,
		rename:        os.Rename,
		items:         map[string]*Item{},
		convs:         map[string]*Conversation{},
		channels:      map[string]Channel{},
	}
}

// Open loads the inbox from stateDir. A missing file gives an empty inbox; a
// corrupt one is renamed aside and logged, and the inbox starts empty.
func Open(stateDir string, opt Options) (*Inbox, error) {
	in := New(opt)
	in.dir = stateDir
	path := filepath.Join(stateDir, FileName)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inbox: read %s: %w", path, err)
	}
	var fd fileData
	if err := json.Unmarshal(b, &fd); err != nil {
		bad := fmt.Sprintf("%s.bad-%d", path, in.clock.Now().Unix())
		in.log.Error("inbox file is corrupt, starting empty", "path", path, "moved_to", bad, "error", err)
		if rerr := os.Rename(path, bad); rerr != nil {
			in.log.Error("inbox: could not move corrupt file aside", "path", path, "error", rerr)
		}
		return in, nil
	}
	for i := range fd.Items {
		it := fd.Items[i]
		in.items[it.ID] = &it
	}
	for i := range fd.Conversations {
		c := fd.Conversations[i]
		in.convs[c.ID] = &c
	}
	for k, v := range fd.Channels {
		in.channels[k] = v
	}
	return in, nil
}

// Save writes the inbox atomically: temp file in the same dir, then rename.
func (in *Inbox) Save() (err error) {
	if in.dir == "" {
		return errors.New("inbox: no state dir")
	}
	in.saveMu.Lock()
	defer in.saveMu.Unlock()

	in.mu.Lock()
	fd := fileData{
		Items:         make([]Item, 0, len(in.items)),
		Conversations: make([]Conversation, 0, len(in.convs)),
		Channels:      make(map[string]Channel, len(in.channels)),
	}
	for _, it := range in.items {
		fd.Items = append(fd.Items, *it)
	}
	for _, c := range in.convs {
		fd.Conversations = append(fd.Conversations, *c)
	}
	for k, v := range in.channels {
		fd.Channels[k] = v
	}
	in.mu.Unlock()
	sort.Slice(fd.Items, func(i, j int) bool { return fd.Items[i].ID < fd.Items[j].ID })
	sort.Slice(fd.Conversations, func(i, j int) bool { return fd.Conversations[i].ID < fd.Conversations[j].ID })

	b, err := json.MarshalIndent(fd, "", "  ")
	if err != nil {
		return fmt.Errorf("inbox: marshal: %w", err)
	}
	if err := os.MkdirAll(in.dir, 0o755); err != nil {
		return fmt.Errorf("inbox: mkdir: %w", err)
	}
	f, err := os.CreateTemp(in.dir, FileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("inbox: temp file: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	if _, err = f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("inbox: write: %w", err)
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("inbox: sync: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("inbox: close: %w", err)
	}
	if err = in.rename(tmp, filepath.Join(in.dir, FileName)); err != nil {
		return fmt.Errorf("inbox: rename: %w", err)
	}
	return nil
}
