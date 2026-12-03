// Package config loads and validates the seat's json settings file.
package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultBridgeAddr    = "127.0.0.1:7390"
	defaultBudget        = 6
	defaultReviewTimeout = "15m"
)

// Config is the seat's settings, read from seat.json.
type Config struct {
	OwnerUserID     string `json:"owner_user_id"`
	BotToken        string `json:"bot_token"`
	AppToken        string `json:"app_token"`
	RoomChannelID   string `json:"room_channel_id"`
	ReviewChannelID string `json:"review_channel_id"`
	OtherBotUserID  string `json:"other_bot_user_id"`
	StateDir        string `json:"state_dir"`
	BridgeAddr      string `json:"bridge_addr"`  // old: read, then ignored
	BridgeToken     string `json:"bridge_token"` // old: read, then ignored
	DefaultBudget   int    `json:"default_budget"`
	ReviewTimeout   string `json:"review_timeout"` // a go duration, like "15m"

	// What the app's setup saves besides; all optional.
	FirstName  string `json:"first_name"`  // the owner's, for the app's strip
	ProjectDir string `json:"project_dir"` // the folder claude works in
	RoomDir    string `json:"room_dir"`    // the folder room questions are answered from
}

// DefaultPath is <user config dir>/veganizer/seat.json.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("config: find user config dir: %w", err)
	}
	return filepath.Join(dir, "veganizer", "seat.json"), nil
}

// Load reads path, applies env overrides and defaults, and validates.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	if v := os.Getenv("VEGANIZER_BOT_TOKEN"); v != "" {
		c.BotToken = v
	}
	if v := os.Getenv("VEGANIZER_APP_TOKEN"); v != "" {
		c.AppToken = v
	}
	if c.BridgeAddr == "" {
		c.BridgeAddr = defaultBridgeAddr
	}
	if c.DefaultBudget == 0 {
		c.DefaultBudget = defaultBudget
	}
	if c.ReviewTimeout == "" {
		c.ReviewTimeout = defaultReviewTimeout
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// CheckLoopback refuses an address whose host is neither "localhost" nor a
// loopback ip. It is the rule of bridge_addr, which nothing listens on any more:
// the field is kept so that old files load.
func CheckLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("config: bridge_addr %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("config: bridge_addr %q must be a loopback address (127.0.0.1, [::1] or localhost)", addr)
}

// Validate reports the first missing required field, wrong token prefix, bad
// review timeout or non-loopback bridge address.
func (c *Config) Validate() error {
	required := []struct{ name, val string }{
		{"owner_user_id", c.OwnerUserID},
		{"bot_token", c.BotToken},
		{"app_token", c.AppToken},
		{"room_channel_id", c.RoomChannelID},
	}
	for _, r := range required {
		if r.val == "" {
			return fmt.Errorf("config: missing required field %q", r.name)
		}
	}
	if !strings.HasPrefix(c.BotToken, "xoxb-") {
		return fmt.Errorf("config: bot_token must start with %q", "xoxb-")
	}
	if !strings.HasPrefix(c.AppToken, "xapp-") {
		return fmt.Errorf("config: app_token must start with %q", "xapp-")
	}
	if c.ReviewTimeout != "" {
		if d, err := time.ParseDuration(c.ReviewTimeout); err != nil || d <= 0 {
			return fmt.Errorf("config: review_timeout must be a positive duration like %q, got %q",
				defaultReviewTimeout, c.ReviewTimeout)
		}
	}
	return CheckLoopback(c.BridgeAddr)
}
