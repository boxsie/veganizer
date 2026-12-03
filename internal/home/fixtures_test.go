package home

import (
	"time"

	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// The fixture states reproduce the people, items, drafts and times of the mock
// frames in testdata.

var (
	room    = Channel{ID: "C0VEGAN", Name: "veganizer", URL: "https://work.slack.com/archives/C0VEGAN"}
	reviews = Channel{ID: "C0PR", Name: "pr-reviews", URL: "https://work.slack.com/archives/C0PR"}
	biscuit = persona.Defaults(room.ID, reviews.ID).Room.ToInbox()
	nitpick = persona.Defaults(room.ID, reviews.ID).Review.ToInbox()
)

func clockAt(hour, minute int) time.Time {
	return time.Date(2026, 11, 26, hour, minute, 0, 0, time.UTC)
}

// item is a fixture inbox item created at 14:minute.
func item(id string, kind inbox.Kind, state inbox.State, version, minute int, draft string) inbox.Item {
	p := biscuit
	if kind == inbox.KindReview {
		p = nitpick
	}
	return inbox.Item{
		ID:        id,
		Kind:      kind,
		State:     state,
		Version:   version,
		Draft:     draft,
		Persona:   p,
		CreatedAt: clockAt(14, minute),
	}
}

func mockState(rows ...Row) State {
	return State{
		Owner:         "morgan",
		Other:         "riley",
		SeatLine:      "🟢 seat online · morgan's claude (cli · windows) · `billing-api`",
		Room:          room,
		Reviews:       reviews,
		DefaultBudget: 6,
		Items:         rows,
	}
}

func emptyState() State { return mockState() }

func q41() Row {
	return Row{
		Item: item("q-41", inbox.KindQuestion, inbox.StateDraftReady, 3, 20,
			"yes: `20261102_invoice_runs.sql` adds `uniq_invoice_runs_period (account_id, period)`. the app-side check in `runs/create.go:88` is still there but now redundant; i'd leave it until the backfill finishes."),
		From:     "riley",
		To:       "your claude",
		Channel:  room,
		Question: "does the q3 migration add a unique index on `invoice_runs`, or is that still on the app side?",
		Turns:    2,
		Budget:   6,
		Detail:   []string{"asked 14:20 · drafted 14:21 · read 2 files"},
		Sources:  []string{"migrations/20261102_invoice_runs.sql", "runs/create.go"},
	}
}

func busyState() State {
	q44 := Row{
		Item: item("q-44", inbox.KindQuestion, inbox.StateDraftReady, 2, 27,
			"`LEDGER_TIMEOUT`, default 8s (`config/ledger.go:14`). prod overrides it to 12s in `deploy/values-prod.yaml`."),
		From:     "riley's claude",
		To:       "your claude",
		Channel:  room,
		Question: "what timeout does the billing worker use when it calls the ledger service?",
		Turns:    1,
		Budget:   6,
		Detail:   []string{"asked 14:27 · drafted 14:28 · read 2 files · uses private context: prod values"},
	}
	pr412 := Row{
		Item:       item("pr-412", inbox.KindReview, inbox.StateReviewing, 1, 28, ""),
		Channel:    reviews,
		PRURL:      "https://github.example/billing-api/pull/412",
		PRLabel:    "billing-api #412 · cap retry backoff at 30s",
		Author:     "riley",
		ReviewLine: "triggered by your 👀 in <https://work.slack.com/archives/C0PR|#pr-reviews>",
		Detail:     []string{"throwaway checkout @ `a1b2c3d` · 6 files · started 14:28 (3m)"},
	}
	pr409 := Row{
		Item: item("pr-409", inbox.KindReview, inbox.StateDraftReady, 2, 22,
			"🔴 `pdf/job.go:41` retries reuse the same idempotency key after the split, so a retry can double-send\n"+
				"🟡 `pdf/render.go:12` template cache is per-process; fine, but worth a comment\n"+
				"🟢 tests cover both halves of the split"),
		Channel:    reviews,
		PRURL:      "https://github.example/billing-api/pull/409",
		PRLabel:    "billing-api #409 · split invoice pdf job",
		Author:     "sam",
		ReviewLine: "triggered by your @-mention in <https://work.slack.com/archives/C0PR|#pr-reviews>",
		Comments:   "3 comments",
		Detail:     []string{"reviewed @ `9f8e7d6` · 14:24 · 11 files"},
	}
	o17 := Row{
		Item: item("o-17", inbox.KindOutgoing, inbox.StateNeedsOK, 1, 29,
			"is `LEDGER_TIMEOUT` the same on the mac release build, or does it read the plist?"),
		From:    "your claude",
		To:      "riley's claude",
		Channel: room,
		Turns:   2,
		Budget:  6,
		Detail:  []string{"asked to answer q-44 fully"},
	}
	o15 := Row{
		Item: item("o-15", inbox.KindOutgoing, inbox.StateWaiting, 2, 21,
			"which migration runs first on the staging reset, `invoice_runs` or `ledger_entries`?"),
		From:    "your claude",
		To:      "riley's claude",
		Channel: room,
		Turns:   3,
		Budget:  6,
		Detail:  []string{"sent 14:22 · riley is checking their claude's draft"},
	}
	st := mockState(q41(), q44, pr412, pr409, o17, o15)
	st.Resolved = []Done{
		{"✅ o-12 · answered 13:05 · \"signing identity comes from `MAC_SIGN_ID`\" · 4/6"},
		{"🚫 o-11 · rejected by riley 11:40 · \"not mine to share, ask ops\" · 2/6"},
		{"✅ q-38 · posted as 🦉 biscuit 10:12 · 1/6 · <https://work.slack.com/archives/C0VEGAN/p1|view>"},
	}
	return st
}

func draftingRow() Row {
	return Row{
		Item:     item("q-45", inbox.KindQuestion, inbox.StateDrafting, 1, 31, ""),
		From:     "riley",
		To:       "your claude",
		Channel:  room,
		Question: "can you check whether the retry in `sync/worker.go` caps before or after jitter?",
		Turns:    1,
		Budget:   6,
		Detail:   []string{"reading `sync/worker.go`, `sync/backoff.go` · started 14:31 (40s)"},
	}
}

func midDraftState() State { return mockState(draftingRow()) }

func budgetHitState() State {
	held := inbox.Conversation{
		ID:      "c-9",
		Budget:  6,
		Turns:   6,
		Stopped: true,
		Held:    "so `ledger_entries` has to run before the `invoice_runs` backfill, or is the fk deferred on staging?",
		HasHeld: true,
		Version: 7,
	}
	return mockState(Row{
		Item:    inbox.Item{Persona: biscuit, CreatedAt: clockAt(14, 40)},
		Conv:    &held,
		From:    "your claude",
		To:      "riley's claude",
		Channel: room,
		Detail:  []string{"topic: staging reset migration order", "last: riley's claude answered 14:40"},
	})
}
