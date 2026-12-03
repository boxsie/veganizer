package onboard

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/slack-go/slack"

	"veganizer/internal/config"
)

// Choice is one line of a pick list.
type Choice struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Names   []string `json:"names"`             // what typed text is looked for in
	Private bool     `json:"private,omitempty"` // a private channel
}

// People are the users who can own a seat: no bots and nobody deleted.
func People(users []slack.User) []Choice {
	var out []Choice
	for _, u := range users {
		// slack doesn't mark its own Slackbot as a bot.
		if !u.IsBot && !u.Deleted && u.ID != "USLACKBOT" {
			out = append(out, Person(u))
		}
	}
	return out
}

// Person is u as a line of a pick list.
func Person(u slack.User) Choice {
	return Choice{
		ID: u.ID,
		Label: fmt.Sprintf("%s (@%s)", cmp.Or(u.RealName, u.Name, u.ID),
			cmp.Or(u.Profile.DisplayName, u.Name, u.ID)),
		Names: []string{u.Name, u.RealName, u.Profile.DisplayName},
	}
}

// Narrow is the choices with a name containing text, ignoring case.
func Narrow(choices []Choice, text string) []Choice {
	text = strings.ToLower(text)
	var out []Choice
	for _, c := range choices {
		if slices.ContainsFunc(c.Names, func(name string) bool {
			return strings.Contains(strings.ToLower(name), text)
		}) {
			out = append(out, c)
		}
	}
	return out
}

// Channels lists the public and private channels the bot is in. api is the bot
// token's client.
func Channels(ctx context.Context, api *slack.Client) ([]Choice, error) {
	params := &slack.GetConversationsForUserParameters{
		Types:           []string{"public_channel", "private_channel"},
		ExcludeArchived: true,
		Limit:           200,
	}
	var out []Choice
	for {
		page, cursor, err := api.GetConversationsForUserContext(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("users.conversations: %w", err)
		}
		for _, c := range page {
			name := "#" + c.Name
			out = append(out, Choice{ID: c.ID, Label: name, Names: []string{name}, Private: c.IsPrivate})
		}
		if cursor == "" {
			return out, nil
		}
		params.Cursor = cursor
	}
}

// RoomMembers lists the ids of everyone in the channel room.
func RoomMembers(ctx context.Context, api *slack.Client, room string) ([]string, error) {
	params := &slack.GetUsersInConversationParameters{ChannelID: room, Limit: 200}
	var out []string
	for {
		page, cursor, err := api.GetUsersInConversationContext(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("conversations.members: %w", err)
		}
		out = append(out, page...)
		if cursor == "" {
			return out, nil
		}
		params.Cursor = cursor
	}
}

// Bots are the bots that can be the other seat's: those among members, self and
// the deleted excluded.
func Bots(users []slack.User, members []string, self string) []Choice {
	var out []Choice
	for _, u := range users {
		if u.IsBot && !u.Deleted && u.ID != self && slices.Contains(members, u.ID) {
			out = append(out, Person(u))
		}
	}
	return out
}

// Answers are the settings setup asks for.
type Answers struct {
	OwnerUserID     string
	BotToken        string
	AppToken        string
	RoomChannelID   string
	ReviewChannelID string // empty is no reviews
	OtherBotUserID  string // empty is no other bot
	ProjectDir      string // empty keeps what is saved
	RoomDir         string // empty keeps what is saved
	FirstName       string // empty keeps what is saved
}

// Saved is the settings in the seat.json at path as they stand, without
// config.Load's defaults, overrides or checks. A missing file holds none.
func Saved(path string) (config.Config, error) {
	_, old, err := saved(path)
	return old, err
}

// saved reads the file that is about to be rewritten: every key as it stands, so
// that those setup doesn't ask about are kept, and the settings in them. A
// missing file is empty.
func saved(path string) (map[string]json.RawMessage, config.Config, error) {
	var old config.Config
	keys := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return keys, old, nil
	}
	if err != nil {
		return nil, old, err
	}
	err = json.Unmarshal(data, &keys)
	if err == nil {
		err = json.Unmarshal(data, &old)
	}
	if err != nil {
		return nil, old, fmt.Errorf("parse %s: %w", path, err)
	}
	if keys == nil { // the file holds null
		keys = map[string]json.RawMessage{}
	}
	return keys, old, nil
}

// Save puts a into the seat.json at path. Keys it doesn't set are kept, as is a
// saved bridge_token and state_dir: a file with neither gets a random token and
// the state folder in folder, the veganizer config folder. The file is only put
// in place once the seat can load it, so a failure leaves path as it was.
func Save(path, folder string, a Answers) error {
	keys, old, err := saved(path)
	if err != nil {
		return err
	}
	bridgeToken := old.BridgeToken
	if bridgeToken == "" {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return fmt.Errorf("make bridge_token: %w", err)
		}
		bridgeToken = hex.EncodeToString(secret)
	}
	values := map[string]string{
		"owner_user_id":     a.OwnerUserID,
		"bot_token":         a.BotToken,
		"app_token":         a.AppToken,
		"room_channel_id":   a.RoomChannelID,
		"review_channel_id": a.ReviewChannelID,
		"other_bot_user_id": a.OtherBotUserID,
		"state_dir":         cmp.Or(old.StateDir, filepath.Join(folder, "state")),
		"bridge_token":      bridgeToken,
	}
	// all optional: an empty one leaves the file's
	for key, value := range map[string]string{
		"project_dir": a.ProjectDir,
		"room_dir":    a.RoomDir,
		"first_name":  a.FirstName,
	} {
		if value != "" {
			values[key] = value
		}
	}
	for key, value := range values {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		keys[key] = raw
	}
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	return replace(path, append(data, '\n'))
}

// SetProject makes dir the project folder of the seat.json at path. Every other
// key is kept. As with Save, the file is only put in place once the seat can load
// it.
func SetProject(path, dir string) error {
	return setKey(path, "project_dir", dir)
}

// SetRoomDir makes dir the room folder of the seat.json at path, as SetProject
// does the project folder.
func SetRoomDir(path, dir string) error {
	return setKey(path, "room_dir", dir)
}

// SetOtherBot makes id the teammate's bot of the seat.json at path, as SetProject
// does the project folder.
func SetOtherBot(path, id string) error {
	return setKey(path, "other_bot_user_id", id)
}

// setKey sets one key of the seat.json at path.
func setKey(path, key, value string) error {
	keys, _, err := saved(path)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	keys[key] = raw
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return err
	}
	return replace(path, append(data, '\n'))
}

// replace writes data to a temporary file beside path and renames that into place
// once the seat can load it, so a failure leaves path as it was.
func replace(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".new-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // already gone once renamed

	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if _, err := config.Load(tmp.Name()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
