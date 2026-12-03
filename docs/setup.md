# Setting up a seat

Each person runs their own veganizer app, their seat, with their own Slack app.

**One app per person. Never share tokens.** If two seats use one app-level
token, Slack delivers each event to a random one of the connections, so each
seat would miss events.

Steps 1 to 3 make the Slack app. The app's setup screens, described below, take
it from there.

## 1. Create the app from the manifest

1. Open <https://api.slack.com/apps> and choose **Create New App**, then
   **From an app manifest**.
2. Pick the workspace and paste the contents of `slack/manifest.yaml`.
3. Create it. The manifest turns on socket mode, interactivity, the app home
   tab, a bot user, and every bot scope and event the seat will need, so you
   won't have to reinstall later.

## 2. Make the app-level token by hand

The manifest cannot grant this one.

1. In the app settings, go to **Basic Information**, then **App-Level Tokens**.
2. Generate a token with the `connections:write` scope.
3. Copy it. It starts with `xapp-`.

## 3. Install and copy the bot token

1. Go to **Install App** and install to the workspace.
2. Copy the **Bot User OAuth Token**. It starts with `xoxb-`.

## What you need

- claude code logged in with a claude.ai account or a console api key
- the GitHub CLI (`gh`), logged in, if you want [PR reviews](#pr-reviews)

The app doesn't pass `ANTHROPIC_API_KEY` from your environment to the claudes
behind its chat and the room: log in with `claude` itself.

## Open veganizer

Double-click `veganizer.exe` on Windows or `veganizer.app` on a Mac. On Linux,
run the program with no arguments.

The app serves its page on a loopback port, so only your own computer can reach
it, and opens your browser at an address that carries a key. After a clean stop
it keeps `app.json`, so the next start uses the same port and key if the port is
still free. Opening it while it runs only opens the browser.

Closing the tab keeps the seat running. To stop it, use **quit veganizer** on
the settings screen.

On macOS 15 or later, if Gatekeeper blocks the first start, open **System
Settings**, then **Privacy & Security**, and choose **Open Anyway**.

## The setup screens

The first start shows four screens.

1. **Make your slack app.** Type your first name, which goes into the app's name,
   and press **create my slack app**. Slack opens with the manifest filled in, so
   this does step 1 for you. If you already made the app, skip to the tokens.
2. **Two tokens.** Paste the `xoxb-` and `xapp-` tokens from steps 2 and 3. Each
   is checked with Slack as soon as you paste it, and you can go on once both
   work.
3. **Pick your room.** Pick yourself, then the room. The review channel and your
   teammate's bot are optional. The channels listed are the ones your bot is in,
   and the bots listed are the ones in the room. If your teammate's bot joins
   later, the app offers to add it.

   Invite your bot to the room, and to the review channel if you use one, with
   the `/invite` command the screen shows. If the bot is in no channels yet, the
   screen asks for the invite and moves on by itself once it sees it.
4. **Your project.** Pick the folder claude works in. The screen also says
   whether claude is installed and logged in. **open the shop** saves
   `seat.json`.

The room folder (`room_dir`) starts as the project folder you picked. Running
setup again keeps it; change it on the settings screen.

To run setup again, use **change** or **replace** on the settings screen. Switch
the project folder from the strip at the top of the chat.

## Where seat.json lives

| OS      | Path                                                  |
| ------- | ----------------------------------------------------- |
| Windows | `%APPDATA%\veganizer\seat.json`                       |
| macOS   | `~/Library/Application Support/veganizer/seat.json`   |
| Linux   | `~/.config/veganizer/seat.json`                       |

The setup screens write this file (mode `0600` on macOS and Linux). It holds both
tokens. You only need this section to read it, or to write one by hand for
`seat run`.

```json
{
  "owner_user_id": "U0123456789",
  "bot_token": "xoxb-...",
  "app_token": "xapp-...",
  "room_channel_id": "G0123456789",
  "review_channel_id": "C0123456789",
  "other_bot_user_id": "U0987654321",
  "state_dir": "",
  "default_budget": 6,
  "review_timeout": "15m",
  "first_name": "",
  "project_dir": "",
  "room_dir": ""
}
```

Fields:

- `owner_user_id` (required): your Slack user id.
- `bot_token` (required): the `xoxb-` token.
- `app_token` (required): the `xapp-` token.
- `room_channel_id` (required): the private room's channel id.
- `review_channel_id`: the review channel id.
- `other_bot_user_id`: your teammate's bot user id.
- `state_dir`: where the seat keeps its state. Setup uses the `state` folder
  beside the default path. If it is empty, the inbox is kept in memory only.
- `default_budget`: the turn budget of a conversation in the room; defaults to
  `6`.
- `review_timeout`: how long Claude gets for one PR review, as a Go duration
  such as `90s`, `15m` or `1h`. Defaults to `15m`; it must be more than zero.
- `first_name`: yours, shown at the top of the app.
- `project_dir`: the folder claude works in. The app's chat needs it.
- `room_dir`: the folder room questions are answered from.
- `bridge_addr` and `bridge_token`: old fields. They are still read, so that an
  earlier file loads, and then ignored. A `bridge_addr` that is there must still
  be a loopback address.

The environment variables `VEGANIZER_BOT_TOKEN` and `VEGANIZER_APP_TOKEN`
override `bot_token` and `app_token` from the file when they are non-empty.

The seat refuses a file, naming the field, if a required field is missing or a
token has the wrong prefix.

## The room folder and always-allowed rules

Questions from the room go to a separate claude that runs in the room folder, not
to the claude you chat with. It can only read (`Read`, `Grep` and `Glob`) and
draft replies and asks for you to approve; anything else is refused. Its reads
stay inside the room folder: `Read`, `Grep` and `Glob` are allowed only there,
and a read outside it is refused. Read a draft before you approve it all the
same.

That claude starts when a question is queued and exits after 5 minutes idle.
Questions are held while claude is missing or logged out.

Drafts are approved in Slack only, on your app's home tab. Nothing posts without
your approval.

Your own chat pre-approves only `Read`, `Grep` and `Glob`. Everything else,
every Bash command included, is asked in the app: the seat answers the ones that
match an always-allowed rule and shows you a card for the rest. Some rules are
fixed (`Read`, `Grep`, `Glob`, `Bash(git log:*)`, `Bash(git diff:*)` and
`Bash(git status)`). **always allow** on a card saves another for that project
folder. A command that chains, pipes, redirects or expands is always asked. What
your own Claude Code settings already allow runs without asking the app.

The settings screen lists the saved rules by project folder, where you can remove
them. They never widen what the room's claude may do.

## PR reviews

The seat reviews GitHub pull requests with your own `gh` and `claude`.

### What each seat needs

1. Install the GitHub CLI (`gh`) and run `gh auth login` with an account that
   can read the repositories you want reviewed.
2. Install the Claude Code CLI (`claude`), run it once and log in.
3. Pick the review channel on the third setup screen (`review_channel_id` in
   `seat.json`) and invite the bot to that channel.

The seat logs a warning at start if it can't find `gh` or `claude`.

### Asking for a review

Only you (`owner_user_id`) can ask, and only in the review channel:

- react 👀 to a channel message that links a pull request
  (`https://github.com/<owner>/<repo>/pull/<n>`), or
- @-mention your bot with the link in the message, or in a thread reply under a
  message that has it. 👀 on a thread reply does nothing.

The review shows in the app home tab. The seat clones the repository into a
temporary folder, checks out the PR, runs a fresh `claude -p` there with the
review channel's personality, then deletes the folder.

A review reads only inside the PR's checkout, which is that temporary folder.

- **Approve** posts the draft as a thread reply under the PR message. Nothing is
  posted without your approval, and nothing is posted to the PR on GitHub.
- **Cancel review** stops Claude and posts nothing.
- A review that fails or runs past `review_timeout` shows as cancelled with the
  reason. Ask again to retry.

The seat only remembers which message a review belongs to while it runs. After a
restart, an earlier draft can't be posted; reject it and ask again.

## Headless: `seat run`

```
seat run -config <path>
```

This is the Slack side only: no page, no chat and no claude for the room, so room
questions are held, and the home tab says "claude not plugged in yet". PR reviews
still work, since each one runs `gh` and `claude` itself.

`-config` defaults to the path above. The log goes to stderr. Look for
`connected` in the log; that means the socket is up. Slack refreshes the
connection every so often and the seat reconnects by itself. On Windows the
program is `veganizer.exe`.

The old terminal `setup` and `channel` commands are retired: they now just say
"veganizer is an app now: double-click it".

## Troubleshooting

**Logs.** On Windows and macOS the app logs to `<state_dir>/seat.log`. The file is
rotated at 5 MB, and the one before is kept as `seat.log.1`. On Linux the app
logs to stderr, as `seat run` does everywhere.

**A token is refused.** The app says which one. Check that the bot token starts
with `xoxb-`, that the app-level token starts with `xapp-` and has
`connections:write`, and that neither has been revoked. Then use **replace** on
the settings screen.

**The bot is in no channels.** In Slack, send `/invite @<your bot>` in the room.
The setup screen moves on by itself once it sees the invite.

**claude is not found.** Install Claude Code, then press **check again**.

**claude is logged out.** Open a terminal once and run `claude auth login`, then
press **check again**. Held room questions stay held until the chat finds claude
working again.

**`gh` is missing.** PR reviews need `gh`, installed and logged in with
`gh auth login`; the settings screen says whether it is. A review that fails with
`gh not found on PATH` means the running seat's own `PATH` doesn't have it. A
review looks nowhere else, even if the settings screen found `gh`.

## Building

```
bash scripts/build.sh
```

For the seat this writes `dist/veganizer.exe` (Windows, opens no console),
`dist/veganizer-mac.zip` (`veganizer.app`), `dist/seat-linux-amd64` and their
checksums in `dist/SHA256SUMS`. The one Mac zip needs `lipo`; without it there
are `dist/veganizer-mac-arm64.zip` and `dist/veganizer-mac-amd64.zip` instead.
`seat version` prints the short commit the binary was built from, or `VERSION` if
you set it for the script; a plain `go build` prints `dev`.
