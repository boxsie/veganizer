package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// logMax is the size seat.log is rotated at.
const logMax = 5 << 20

// rotatingLog is a log file that stays under max bytes: a write that would take
// it past that first moves it to <path>.1, replacing the one before. A single
// write larger than max goes whole into a file of its own.
type rotatingLog struct {
	mu   sync.Mutex
	path string
	max  int64
	file *os.File // nil once closed, or if it couldn't be reopened
	size int64
}

// openLog opens path for appending, making its folder if need be.
func openLog(path string, max int64) (*rotatingLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l := &rotatingLog{path: path, max: max}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

// open opens the file and counts what it already holds.
func (l *rotatingLog) open() error {
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	l.file, l.size = f, info.Size()
	return nil
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil && l.size > 0 && l.size+int64(len(p)) > l.max {
		// Windows renames no file that is open, so close it first. If the rename
		// fails (a second launch holding it too), the same file is reopened and
		// grows until a later write can move it.
		_ = l.file.Close()
		l.file = nil
		_ = os.Rename(l.path, l.path+".1")
	}
	if l.file == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
}

// Close closes the file.
func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
