package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"veganizer/internal/app"
	"veganizer/internal/config"
)

// openBrowser is what bare `seat` opens its page with. Tests replace it.
var openBrowser = app.OpenBrowser

// runApp is bare `seat`, or a double-click: it serves the app and opens the
// browser at it until ctx is done or it is interrupted. If the app is already
// running it only opens the browser. It returns the exit code.
func runApp(ctx context.Context) int {
	return serveApp(ctx, openBrowser)
}

// runServed is `seat app --serve`, the seat the mac launcher starts: runApp
// without the browser, which the launcher opens.
func runServed(ctx context.Context) int {
	return serveApp(ctx, func(string) error { return nil })
}

// appState reads seat.json, at configPath, for where the app keeps its state and
// whether it is set up. cfgErr is why seat.json is no good; one that isn't there
// yet is no error. An empty stateDir means there is nowhere to look, and cfgErr
// says why.
func appState() (stateDir, configPath string, setUp bool, cfgErr error) {
	defPath, err := config.DefaultPath()
	if err != nil {
		return "", "", false, err
	}
	// the state_dir setup gives a new seat.json
	stateDir = filepath.Join(filepath.Dir(defPath), "state")
	cfg, err := config.Load(defPath)
	if errors.Is(err, fs.ErrNotExist) {
		return stateDir, defPath, false, nil
	}
	if err != nil {
		return stateDir, defPath, false, err
	}
	if cfg.StateDir != "" {
		stateDir = cfg.StateDir
	}
	return stateDir, defPath, true, nil
}

// logsToFile reports whether the app on goos logs to seat.log: the windows
// program and the mac app have no terminal to log to.
func logsToFile(goos string) bool {
	return goos == "windows" || goos == "darwin"
}

// serveApp is the app: it opens its page with open. It returns the exit code.
func serveApp(ctx context.Context, open func(url string) error) int {
	logger := log.New(os.Stderr, "seat: ", log.LstdFlags)
	stateDir, configPath, setUp, cfgErr := appState()
	if stateDir == "" {
		logger.Printf("%v", cfgErr)
		return 1
	}
	// stderr stays if the file can't be opened
	if logsToFile(runtime.GOOS) {
		if lw, lerr := openLog(filepath.Join(stateDir, "seat.log"), logMax); lerr != nil {
			logger.Printf("%v", lerr)
		} else {
			logger.SetOutput(lw)
			defer func() { _ = lw.Close() }()
		}
	}
	if cfgErr != nil {
		logger.Printf("%v", cfgErr) // there, but no good: the page shows setup
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := app.Run(ctx, app.Options{
		StateDir:   stateDir,
		ConfigPath: configPath,
		Version:    version,
		SetUp:      setUp,
		Open:       open,
		Log:        logger,
		// what `seat run` starts, in this process; seat.json is read at each start
		Slack: func(ctx context.Context, sink app.SlackSink) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return startSeat(ctx, cfg, logger, sink)
		},
	})
	if err != nil {
		logger.Printf("%v", err)
		return 1
	}
	return 0
}

// runDemo is `seat -demo`: the app with a canned chat behind it. Its state is a
// directory of its own, removed afterwards: it reads no seat.json and leaves a
// running seat's state alone. It returns the exit code.
func runDemo(ctx context.Context) int {
	logger := log.New(os.Stderr, "seat: ", log.LstdFlags)
	stateDir, err := os.MkdirTemp("", "veganizer-demo-*")
	if err != nil {
		logger.Printf("%v", err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(stateDir); err != nil {
			logger.Printf("%v", err)
		}
	}()

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = app.Run(ctx, app.Options{
		StateDir: stateDir,
		Version:  version,
		SetUp:    true,
		Demo:     true,
		Open:     openBrowser,
		Log:      logger,
	})
	if err != nil {
		logger.Printf("%v", err)
		return 1
	}
	return 0
}
