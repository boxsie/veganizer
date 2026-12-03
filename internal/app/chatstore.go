package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"veganizer/internal/seatmcp"
)

// recentCap is how many folders the recent ones are.
const recentCap = 8

// chatStore is claude/chat.json: what the chat keeps for each project folder,
// which folders it worked in lately, and the sessions of the room's claude. It is
// safe for concurrent use.
type chatStore struct {
	path string

	mu   sync.Mutex
	kept chatFile
}

// chatFile is what chat.json holds.
type chatFile struct {
	Folders map[string]chatFolder `json:"folders"` // by cleaned folder
	Recent  []string              `json:"recent"`  // cleaned folders, newest first

	// RoomSessions is the session of the room's claude to resume, by cleaned room
	// folder. It is apart from Folders: neither claude resumes the other's.
	RoomSessions map[string]string `json:"room_sessions,omitempty"`
}

// chatFolder is one project folder's: the session to resume there, and its
// always-allow rules.
type chatFolder struct {
	SessionID string   `json:"session_id"`
	Rules     []string `json:"rules"`
}

// loadChatStore reads the chat.json at path; one that isn't there holds nothing.
// The store it returns can be used even when it fails: it is then empty, and the
// next save replaces the file.
func loadChatStore(path string) (*chatStore, error) {
	st := &chatStore{path: path, kept: chatFile{Folders: map[string]chatFolder{}}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	var read chatFile
	if err := json.Unmarshal(data, &read); err != nil {
		return st, fmt.Errorf("parse %s: %w", path, err)
	}
	for dir, folder := range read.Folders {
		st.kept.Folders[filepath.Clean(dir)] = folder
	}
	for dir, id := range read.RoomSessions {
		st.setRoomSession(filepath.Clean(dir), id)
	}
	// oldest first, so that the newest ends up in front
	for _, dir := range slices.Backward(read.Recent) {
		if dir != "" {
			st.kept.Recent = putFirst(st.kept.Recent, filepath.Clean(dir))
		}
	}
	return st, nil
}

// putFirst is recent with dir in front: once, and recentCap folders at most.
func putFirst(recent []string, dir string) []string {
	out := []string{dir}
	for _, other := range recent {
		if other != dir && len(out) < recentCap {
			out = append(out, other)
		}
	}
	return out
}

// addRecent keeps dir as the folder worked in last.
func (st *chatStore) addRecent(dir string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.kept.Recent = putFirst(st.kept.Recent, filepath.Clean(dir))
	return st.write()
}

// recent is the folders worked in lately, newest first. It is never nil.
func (st *chatStore) recent() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string{}, st.kept.Recent...)
}

// rules is the saved always-allow rules, as the permission check takes them.
func (st *chatStore) rules() *seatmcp.Rules {
	st.mu.Lock()
	defer st.mu.Unlock()
	rules := seatmcp.NewRules()
	for dir, folder := range st.kept.Folders {
		for _, rule := range folder.Rules {
			rules.Add(dir, rule)
		}
	}
	return rules
}

// folder is what is kept for dir.
func (st *chatStore) folder(dir string) chatFolder {
	st.mu.Lock()
	defer st.mu.Unlock()
	folder := st.kept.Folders[filepath.Clean(dir)]
	folder.Rules = slices.Clone(folder.Rules)
	return folder
}

// saveSession keeps id as the session to resume in dir.
func (st *chatStore) saveSession(dir, id string) error {
	return st.save(dir, func(folder *chatFolder) { folder.SessionID = id })
}

// forgetSession drops id as the session to resume in dir. A session saved there
// since stays.
func (st *chatStore) forgetSession(dir, id string) error {
	return st.save(dir, func(folder *chatFolder) {
		if folder.SessionID == id {
			folder.SessionID = ""
		}
	})
}

// saveRule keeps rule among dir's always-allow rules.
func (st *chatStore) saveRule(dir, rule string) error {
	return st.save(dir, func(folder *chatFolder) {
		if !slices.Contains(folder.Rules, rule) {
			folder.Rules = append(folder.Rules, rule)
		}
	})
}

// removeRule drops rule from dir's always-allow rules.
func (st *chatStore) removeRule(dir, rule string) error {
	return st.save(dir, func(folder *chatFolder) {
		folder.Rules = slices.DeleteFunc(folder.Rules, func(kept string) bool { return kept == rule })
	})
}

// savedRules is a copy of the always-allow rules of each folder that has any, by
// cleaned folder.
func (st *chatStore) savedRules() map[string][]string {
	st.mu.Lock()
	defer st.mu.Unlock()
	rules := map[string][]string{}
	for dir, folder := range st.kept.Folders {
		if len(folder.Rules) > 0 {
			rules[dir] = slices.Clone(folder.Rules)
		}
	}
	return rules
}

// roomSession is the session the room's claude is to resume in dir; empty is
// none.
func (st *chatStore) roomSession(dir string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.kept.RoomSessions[filepath.Clean(dir)]
}

// saveRoomSession keeps id as the session the room's claude is to resume in dir.
func (st *chatStore) saveRoomSession(dir, id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.setRoomSession(filepath.Clean(dir), id)
	return st.write()
}

// forgetRoomSession drops id as the room's session in dir. A session saved there
// since stays.
func (st *chatStore) forgetRoomSession(dir, id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	dir = filepath.Clean(dir)
	if st.kept.RoomSessions[dir] != id {
		return nil
	}
	delete(st.kept.RoomSessions, dir)
	return st.write()
}

// setRoomSession puts id under dir, a cleaned folder. st.mu is held, or st isn't
// shared yet.
func (st *chatStore) setRoomSession(dir, id string) {
	if st.kept.RoomSessions == nil {
		st.kept.RoomSessions = map[string]string{}
	}
	st.kept.RoomSessions[dir] = id
}

// save changes what is kept for dir and writes the file.
func (st *chatStore) save(dir string, change func(*chatFolder)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	dir = filepath.Clean(dir)
	folder := st.kept.Folders[dir]
	change(&folder)
	st.kept.Folders[dir] = folder
	return st.write()
}

// write writes the file, readable by this user only. st.mu is held.
func (st *chatStore) write() error {
	data, err := json.Marshal(st.kept)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	return writePrivate(st.path, data)
}
