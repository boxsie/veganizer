package onboard

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/slack-go/slack"

	"veganizer/internal/config"
)

const listUsers = `[
	{"id":"U0OWNER","name":"ada","real_name":"Ada Park","profile":{"display_name":"ada"}},
	{"id":"U0MATE","name":"bode","real_name":"Ben Ode","profile":{"display_name":"benny"}},
	{"id":"U0GONE","name":"gone","real_name":"Old Hand","deleted":true},
	{"id":"UBOT","name":"seatbot","real_name":"Seat Bot","is_bot":true},
	{"id":"UOTHERBOT","name":"otherbot","real_name":"Other Seat","is_bot":true},
	{"id":"UDEADBOT","name":"deadbot","real_name":"Dead Bot","is_bot":true,"deleted":true},
	{"id":"UAWAYBOT","name":"awaybot","real_name":"Away Bot","is_bot":true},
	{"id":"USLACKBOT","name":"slackbot","real_name":"Slackbot"}
]`

// listSlack answers the pick lists' methods, one channel and one member a page,
// and refuses the method refuse. It returns a client of it.
func listSlack(t *testing.T, refuse string) *slack.Client {
	t.Helper()
	channels := []map[string]any{
		{"id": "C0ROOM", "name": "room", "is_private": true},
		{"id": "C0PR", "name": "reviews"},
		{"id": "C0GEN", "name": "general"},
	}
	members := []string{"U0OWNER", "UBOT", "UOTHERBOT", "UDEADBOT"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		// page answers the item the cursor names, and the cursor after it
		page := func(ids []string) (int, map[string]string) {
			i := max(slices.Index(ids, r.FormValue("cursor")), 0)
			next := ""
			if i+1 < len(ids) {
				next = ids[i+1]
			}
			return i, map[string]string{"next_cursor": next}
		}
		reply := map[string]any{"ok": true}
		switch {
		case method == refuse:
			reply = map[string]any{"ok": false, "error": "missing_scope"}
		case method == "users.conversations":
			if r.FormValue("types") != "public_channel,private_channel" || r.FormValue("exclude_archived") != "true" {
				t.Errorf("users.conversations asked with %v", r.Form)
			}
			i, meta := page([]string{"C0ROOM", "C0PR", "C0GEN"})
			reply["channels"], reply["response_metadata"] = channels[i:i+1], meta
		case method == "conversations.members" && r.FormValue("channel") == "C0ROOM":
			i, meta := page(members)
			reply["members"], reply["response_metadata"] = members[i:i+1], meta
		case method == "users.list":
			reply["members"] = json.RawMessage(listUsers)
		default:
			reply = map[string]any{"ok": false, "error": "unknown_method"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return slack.New(testBot, slack.OptionAPIURL(srv.URL+"/"))
}

func choiceIDs(choices []Choice) []string {
	var out []string
	for _, c := range choices {
		out = append(out, c.ID)
	}
	return out
}

func TestPickLists(t *testing.T) {
	api := listSlack(t, "")
	ctx := t.Context()
	users, err := api.GetUsersContext(ctx)
	if err != nil {
		t.Fatal(err)
	}

	people := People(users)
	if got, want := choiceIDs(people), []string{"U0OWNER", "U0MATE"}; !slices.Equal(got, want) {
		t.Errorf("People = %v, want %v", got, want)
	}
	want := Choice{ID: "U0MATE", Label: "Ben Ode (@benny)", Names: []string{"bode", "Ben Ode", "benny"}}
	if !reflect.DeepEqual(people[1], want) {
		t.Errorf("Person = %+v, want %+v", people[1], want)
	}
	for text, want := range map[string][]string{
		"bode":  {"U0MATE"},  // name
		"n od":  {"U0MATE"},  // real name
		"BENNY": {"U0MATE"},  // display name
		"park":  {"U0OWNER"}, // real name
		"":      {"U0OWNER", "U0MATE"},
		"zzz":   nil,
	} {
		if got := choiceIDs(Narrow(people, text)); !slices.Equal(got, want) {
			t.Errorf("Narrow %q = %v, want %v", text, got, want)
		}
	}

	channels, err := Channels(ctx, api)
	if err != nil {
		t.Fatal(err)
	}
	wantChannels := []Choice{
		{ID: "C0ROOM", Label: "#room", Names: []string{"#room"}, Private: true},
		{ID: "C0PR", Label: "#reviews", Names: []string{"#reviews"}},
		{ID: "C0GEN", Label: "#general", Names: []string{"#general"}},
	}
	if !reflect.DeepEqual(channels, wantChannels) {
		t.Errorf("Channels = %+v, want every page: %+v", channels, wantChannels)
	}

	members, err := RoomMembers(ctx, api, "C0ROOM")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"U0OWNER", "UBOT", "UOTHERBOT", "UDEADBOT"}; !slices.Equal(members, want) {
		t.Errorf("RoomMembers = %v, want every page: %v", members, want)
	}
	// not self, nobody deleted, nobody outside the room and no person
	if got, want := choiceIDs(Bots(users, members, "UBOT")), []string{"UOTHERBOT"}; !slices.Equal(got, want) {
		t.Errorf("Bots = %v, want %v", got, want)
	}
}

func TestPickListsNameTheRefusedMethod(t *testing.T) {
	if _, err := Channels(t.Context(), listSlack(t, "users.conversations")); err == nil ||
		!strings.Contains(err.Error(), "users.conversations: missing_scope") {
		t.Errorf("Channels = %v", err)
	}
	if _, err := RoomMembers(t.Context(), listSlack(t, "conversations.members"), "C0ROOM"); err == nil ||
		!strings.Contains(err.Error(), "conversations.members: missing_scope") {
		t.Errorf("RoomMembers = %v", err)
	}
}

var answers = Answers{
	OwnerUserID:     "U0OWNER",
	BotToken:        testBot,
	AppToken:        testApp,
	RoomChannelID:   "C0ROOM",
	ReviewChannelID: "C0PR",
	OtherBotUserID:  "UOTHERBOT",
	ProjectDir:      "/code/web",
	RoomDir:         "/code/room",
	FirstName:       "Ada",
}

// kept is a file with settings Save doesn't ask about and a key it doesn't know.
const kept = `{
  "owner_user_id": "U0MATE",
  "state_dir": "/kept/state",
  "bridge_addr": "127.0.0.1:7999",
  "bridge_token": "kept",
  "default_budget": 3,
  "review_timeout": "20m",
  "project_dir": "/old/project",
  "room_dir": "/old/room",
  "first_name": "Old",
  "unknown": {"nested": [1, 2]}
}`

// saveTo writes existing, if any, to a seat.json in a new folder, and is where.
func saveTo(t *testing.T, existing string) (path, folder string) {
	t.Helper()
	// config.Load reads the real environment
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	path = filepath.Join(t.TempDir(), "elsewhere", "seat.json")
	if existing != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path, filepath.Join(t.TempDir(), "veganizer")
}

// keys is every key of the file at path.
func keys(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSaveANewFile(t *testing.T) {
	path, folder := saveTo(t, "")
	if err := Save(path, folder, answers); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{
		OwnerUserID:     "U0OWNER",
		BotToken:        testBot,
		AppToken:        testApp,
		RoomChannelID:   "C0ROOM",
		ReviewChannelID: "C0PR",
		OtherBotUserID:  "UOTHERBOT",
		StateDir:        filepath.Join(folder, "state"),
		ProjectDir:      "/code/web",
		RoomDir:         "/code/room",
		FirstName:       "Ada",
		// config.Load's defaults
		BridgeAddr:    "127.0.0.1:7390",
		DefaultBudget: 6,
		ReviewTimeout: "15m",
		BridgeToken:   cfg.BridgeToken, // random; checked below
	}
	if *cfg != want {
		t.Errorf("config = %+v, want %+v", *cfg, want)
	}
	if b, err := hex.DecodeString(cfg.BridgeToken); err != nil || len(b) != 32 || len(cfg.BridgeToken) != 64 {
		t.Errorf("bridge_token = %q (%v), want 64 hex characters", cfg.BridgeToken, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// a windows host has no such mode bits
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	if left, err := os.ReadDir(filepath.Dir(path)); err != nil || len(left) != 1 {
		t.Errorf("left %v (%v), want seat.json only", left, err)
	}

	second, _ := saveTo(t, "")
	if err := Save(second, folder, answers); err != nil {
		t.Fatal(err)
	}
	if again, err := Saved(second); err != nil || again.BridgeToken == cfg.BridgeToken {
		t.Errorf("two new files share the bridge_token %q (%v)", again.BridgeToken, err)
	}
}

func TestSaveKeepsWhatItDoesNotAsk(t *testing.T) {
	path, folder := saveTo(t, kept)
	// a file open to others comes out private
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	want := keys(t, path)
	if err := Save(path, folder, answers); err != nil {
		t.Fatal(err)
	}
	maps.Copy(want, map[string]any{
		"owner_user_id":     "U0OWNER",
		"bot_token":         testBot,
		"app_token":         testApp,
		"room_channel_id":   "C0ROOM",
		"review_channel_id": "C0PR",
		"other_bot_user_id": "UOTHERBOT",
		"project_dir":       "/code/web",
		"room_dir":          "/code/room",
		"first_name":        "Ada",
	})
	if got := keys(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v (%v)", info.Mode(), err)
	}

	// empty folders and an empty name keep what is saved; the optional picks clear
	none := answers
	none.ProjectDir, none.RoomDir, none.FirstName = "", "", ""
	none.ReviewChannelID, none.OtherBotUserID = "", ""
	if err := Save(path, folder, none); err != nil {
		t.Fatal(err)
	}
	want["review_channel_id"], want["other_bot_user_id"] = "", ""
	if got := keys(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	// and in a file that has none of them, they aren't made up
	path, folder = saveTo(t, "")
	if err := Save(path, folder, none); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"project_dir", "room_dir", "first_name", "bridge_addr", "default_budget"} {
		if _, ok := keys(t, path)[key]; ok {
			t.Errorf("wrote %s", key)
		}
	}
}

func TestSetProject(t *testing.T) {
	path, folder := saveTo(t, "")
	if err := Save(path, folder, answers); err != nil {
		t.Fatal(err)
	}
	// a key no setting names is kept too
	want := keys(t, path)
	want["unknown"] = map[string]any{"nested": []any{1.0, 2.0}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetProject(path, "/code/api"); err != nil {
		t.Fatal(err)
	}
	want["project_dir"] = "/code/api"
	if got := keys(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	if cfg, err := config.Load(path); err != nil || cfg.ProjectDir != "/code/api" {
		t.Errorf("the seat loads %+v (%v)", cfg, err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v (%v)", info.Mode(), err)
	}

	// a file the seat couldn't load is left as it was, and none is made up
	const broken = `{"bridge_addr":"0.0.0.0:7390"}`
	path, _ = saveTo(t, broken)
	if err := SetProject(path, "/code/api"); err == nil {
		t.Error("SetProject put in place a file the seat can't load")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != broken {
		t.Errorf("the file is now %q (%v)", got, err)
	}
	path, _ = saveTo(t, "")
	if err := SetProject(path, "/code/api"); err == nil {
		t.Error("SetProject made a seat.json of one key")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("there is a file at %s (%v)", path, err)
	}
}

func TestSetRoomDir(t *testing.T) {
	path, folder := saveTo(t, "")
	if err := Save(path, folder, answers); err != nil {
		t.Fatal(err)
	}
	// a key no setting names is kept too
	want := keys(t, path)
	want["unknown"] = map[string]any{"nested": []any{1.0, 2.0}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetRoomDir(path, "/code/api"); err != nil {
		t.Fatal(err)
	}
	want["room_dir"] = "/code/api"
	if got := keys(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	if cfg, err := config.Load(path); err != nil || cfg.RoomDir != "/code/api" || cfg.ProjectDir != "/code/web" {
		t.Errorf("the seat loads %+v (%v)", cfg, err)
	}

	// none is made up
	path, _ = saveTo(t, "")
	if err := SetRoomDir(path, "/code/api"); err == nil {
		t.Error("SetRoomDir made a seat.json of one key")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("there is a file at %s (%v)", path, err)
	}
}

func TestSetOtherBot(t *testing.T) {
	path, folder := saveTo(t, "")
	first := answers
	first.OtherBotUserID = ""
	if err := Save(path, folder, first); err != nil {
		t.Fatal(err)
	}
	// a key no setting names is kept too
	want := keys(t, path)
	want["unknown"] = map[string]any{"nested": []any{1.0, 2.0}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetOtherBot(path, "U0THEIRS"); err != nil {
		t.Fatal(err)
	}
	want["other_bot_user_id"] = "U0THEIRS"
	if got := keys(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
	if cfg, err := config.Load(path); err != nil || cfg.OtherBotUserID != "U0THEIRS" {
		t.Errorf("the seat loads %+v (%v)", cfg, err)
	}

	// none is made up
	path, _ = saveTo(t, "")
	if err := SetOtherBot(path, "U0THEIRS"); err == nil {
		t.Error("SetOtherBot made a seat.json of one key")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("there is a file at %s (%v)", path, err)
	}
}

// A file the seat couldn't load is never put in place, and one Save can't read is
// left alone.
func TestSaveFailureLeavesTheFile(t *testing.T) {
	noRoom := answers
	noRoom.RoomChannelID = ""
	for _, tc := range []struct {
		existing, want string
		answers        Answers
	}{
		{`{"bridge_addr":"0.0.0.0:7390"}`, "loopback", answers},
		{`not json`, "parse ", answers},
		{kept, "room_channel_id", noRoom},
	} {
		path, folder := saveTo(t, tc.existing)
		err := Save(path, folder, tc.answers)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: Save = %v, want it to say %q", tc.existing, err, tc.want)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != tc.existing {
			t.Errorf("%q: the file is now %q (%v)", tc.existing, got, err)
		}
		if left, err := os.ReadDir(filepath.Dir(path)); err != nil || len(left) != 1 {
			t.Errorf("%q: left %v (%v), want seat.json only", tc.existing, left, err)
		}
	}
}
