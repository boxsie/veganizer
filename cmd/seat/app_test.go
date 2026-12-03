package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// The demo needs no seat.json and leaves the seat's own state alone.
func TestRunDemo(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only linux's config dir follows XDG_CONFIG_HOME")
	}
	dir, tmp := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("TMPDIR", tmp) // where the demo's own state goes
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")

	opened := make(chan string, 1)
	was := openBrowser
	t.Cleanup(func() { openBrowser = was })
	openBrowser = func(url string) error {
		opened <- url
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	code := make(chan int, 1)
	go func() { code <- runDemo(ctx) }()

	var url string
	select {
	case url = <-opened:
	case c := <-code:
		t.Fatalf("runDemo returned %d without opening the browser", c)
	case <-time.After(10 * time.Second):
		t.Fatal("the browser was never opened")
	}
	// runDemo must be over before openBrowser is put back
	defer func() {
		cancel()
		select {
		case c := <-code:
			if c != 0 {
				t.Errorf("exit code %d, want 0", c)
			}
		case <-time.After(10 * time.Second):
			t.Error("runDemo didn't return")
			return
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Errorf("the demo left %v behind (%v)", left, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "veganizer")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the demo made the seat's own config dir: %v", err)
		}
	}()

	if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.Contains(url, "/?k=") {
		t.Errorf("opened %q, want a keyed loopback url", url)
	}
	if found, err := filepath.Glob(filepath.Join(tmp, "*", "app.json")); err != nil || len(found) != 1 {
		t.Errorf("app.json files in the temp dir: %q (%v), want one", found, err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	res, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	doc, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SHOP OPEN", "nothing said yet.", "this is the demo"} {
		if res.StatusCode != http.StatusOK || !strings.Contains(string(doc), want) {
			t.Errorf("page: status %d, want 200 with %q:\n%s", res.StatusCode, want, doc)
		}
	}
}

func TestRunApp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only linux's config dir follows XDG_CONFIG_HOME")
	}
	for _, tc := range []struct {
		name  string
		setUp bool
		want  string // on the page
	}{
		{"before setup", false, "open the shop"},
		{"set up, with its own state_dir", true, "⚙ settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("HOME", dir)
			t.Setenv("VEGANIZER_BOT_TOKEN", "")
			t.Setenv("VEGANIZER_APP_TOKEN", "")
			state := filepath.Join(dir, "veganizer", "state")
			if tc.setUp {
				state = filepath.Join(dir, "elsewhere")
				data, err := json.Marshal(map[string]string{
					"owner_user_id":   "U0OWNER",
					"bot_token":       "xoxb-test",
					"app_token":       "xapp-test",
					"room_channel_id": "C0ROOM",
					"state_dir":       state,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(dir, "veganizer"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "veganizer", "seat.json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			opened := make(chan string, 1)
			was := openBrowser
			t.Cleanup(func() { openBrowser = was })
			openBrowser = func(url string) error {
				opened <- url
				return nil
			}
			// a set-up seat starts its slack side: that stays on this machine
			slackFake := newSeatSlack(t)
			slackFake.set("auth.test", "invalid_auth")
			wasAPI := slackAPI
			t.Cleanup(func() { slackAPI = wasAPI })
			slackAPI = slackFake.url
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			code := make(chan int, 1)
			go func() { code <- runApp(ctx) }()

			var url string
			select {
			case url = <-opened:
			case c := <-code:
				t.Fatalf("runApp returned %d without opening the browser", c)
			case <-time.After(10 * time.Second):
				t.Fatal("the browser was never opened")
			}
			// runApp must be over before openBrowser is put back
			defer func() {
				cancel()
				select {
				case c := <-code:
					if c != 0 {
						t.Errorf("exit code %d, want 0", c)
					}
				case <-time.After(10 * time.Second):
					t.Error("runApp didn't return")
				}
			}()

			if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.Contains(url, "/?k=") {
				t.Errorf("opened %q, want a keyed loopback url", url)
			}
			if _, err := os.Stat(filepath.Join(state, "app.json")); err != nil {
				t.Error(err)
			}
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
			res, err := client.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			doc, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusOK || !strings.Contains(string(doc), tc.want) {
				t.Errorf("page: status %d, want 200 with %q:\n%s", res.StatusCode, tc.want, doc)
			}
			// the slack side starts from seat.json, once there is one
			if !tc.setUp {
				if calls := slackFake.called(); len(calls) != 0 {
					t.Errorf("slack was asked %q before setup", calls)
				}
				return
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if slices.Contains(slackFake.called(), "auth.test xoxb-test") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("slack was asked %q, want auth.test with the saved token", slackFake.called())
				}
			}
		})
	}
}
