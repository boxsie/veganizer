package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodJSON = `{
  "owner_user_id": "U1",
  "bot_token": "xoxb-file",
  "app_token": "xapp-file",
  "room_channel_id": "G1"
}`

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "seat.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func clearEnv(t *testing.T) {
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
}

func TestMissingRoomChannelNamesField(t *testing.T) {
	clearEnv(t)
	p := write(t, `{"owner_user_id":"U1","bot_token":"xoxb-a","app_token":"xapp-a"}`)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "room_channel_id") {
		t.Fatalf("want error naming room_channel_id, got %v", err)
	}
}

func TestWrongTokenPrefix(t *testing.T) {
	clearEnv(t)
	p := write(t, `{"owner_user_id":"U1","bot_token":"xapp-a","app_token":"xapp-a","room_channel_id":"G1"}`)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "bot_token") {
		t.Fatalf("want error naming bot_token, got %v", err)
	}
	p = write(t, `{"owner_user_id":"U1","bot_token":"xoxb-a","app_token":"xoxb-a","room_channel_id":"G1"}`)
	_, err = Load(p)
	if err == nil || !strings.Contains(err.Error(), "app_token") {
		t.Fatalf("want error naming app_token, got %v", err)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Setenv("VEGANIZER_BOT_TOKEN", "xoxb-env")
	t.Setenv("VEGANIZER_APP_TOKEN", "xapp-env")
	c, err := Load(write(t, goodJSON))
	if err != nil {
		t.Fatal(err)
	}
	if c.BotToken != "xoxb-env" || c.AppToken != "xapp-env" {
		t.Fatalf("env did not win: %q %q", c.BotToken, c.AppToken)
	}
}

func TestDefaults(t *testing.T) {
	clearEnv(t)
	c, err := Load(write(t, goodJSON))
	if err != nil {
		t.Fatal(err)
	}
	if c.BridgeAddr != "127.0.0.1:7390" {
		t.Fatalf("bridge_addr = %q", c.BridgeAddr)
	}
	if c.DefaultBudget != 6 {
		t.Fatalf("default_budget = %d", c.DefaultBudget)
	}
	if c.BotToken != "xoxb-file" {
		t.Fatalf("bot_token = %q", c.BotToken)
	}
}

// The app's setup saves three optional fields; a key nobody knows is no error.
func TestSetupFields(t *testing.T) {
	clearEnv(t)
	c, err := Load(write(t, strings.Replace(goodJSON, "{",
		`{"first_name":"Ada","project_dir":"/code/web","room_dir":"/code/room","unknown":{"nested":[1]},`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.FirstName != "Ada" || c.ProjectDir != "/code/web" || c.RoomDir != "/code/room" {
		t.Errorf("config = %+v", *c)
	}
	if c, err = Load(write(t, goodJSON)); err != nil || c.FirstName != "" || c.ProjectDir != "" || c.RoomDir != "" {
		t.Errorf("without them: %+v, %v", c, err)
	}
}

func TestReviewTimeout(t *testing.T) {
	clearEnv(t)
	with := func(v string) string {
		return write(t, strings.Replace(goodJSON, "{", `{"review_timeout":"`+v+`",`, 1))
	}
	c, err := Load(write(t, goodJSON))
	if err != nil {
		t.Fatal(err)
	}
	if c.ReviewTimeout != "15m" {
		t.Fatalf("default review_timeout = %q", c.ReviewTimeout)
	}
	if c, err = Load(with("90s")); err != nil || c.ReviewTimeout != "90s" {
		t.Fatalf("90s: %+v, %v", c, err)
	}
	for _, bad := range []string{"soon", "15", "0s", "-1m"} {
		_, err := Load(with(bad))
		if err == nil || !strings.Contains(err.Error(), "review_timeout") {
			t.Errorf("%q: want error naming review_timeout, got %v", bad, err)
		}
	}
}

func TestNonLoopbackBridgeAddr(t *testing.T) {
	clearEnv(t)
	load := func(addr string) error {
		_, err := Load(write(t, `{"owner_user_id":"U1","bot_token":"xoxb-a","app_token":"xapp-a",`+
			`"room_channel_id":"G1","bridge_addr":"`+addr+`"}`))
		return err
	}
	for _, addr := range []string{"0.0.0.0:7390", "192.168.1.5:7390", ":7390", "[::]:7390", "example.com:7390", "127.0.0.1"} {
		if err := load(addr); err == nil || !strings.Contains(err.Error(), "bridge_addr") {
			t.Errorf("%s: want error naming bridge_addr, got %v", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:7390", "[::1]:7390", "localhost:7390"} {
		if err := load(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

// A file an earlier seat wrote still names the bridge.
func TestOldBridgeFieldsLoad(t *testing.T) {
	clearEnv(t)
	c, err := Load(write(t, strings.Replace(goodJSON, "{",
		`{"bridge_addr":"127.0.0.1:7390","bridge_token":"old-secret",`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if c.BridgeAddr != "127.0.0.1:7390" || c.BridgeToken != "old-secret" {
		t.Errorf("config = %+v", *c)
	}
}

func TestDefaultPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Skip(err)
	}
	got, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "veganizer", "seat.json"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
