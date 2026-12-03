package claude

import "testing"

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		text string
		want Failure
	}{
		{"Failed to authenticate. API Error: 401 {\"type\":\"error\"}", Auth},
		{"\n  Failed to authenticate", Auth},
		{"API Error: 401", Auth},
		{"API Error: 429", Transient},
		{"API Error: 500", Transient},
		{"API Error: 503", Transient},
		{"Overloaded", Transient},
		{"the api is overloaded, try later", Transient},
		// Auth comes first.
		{"API Error: 401 overloaded", Auth},
		{"API Error: 400", Other},
		{"it said: Failed to authenticate", Other},
		{"something else", Other},
		{"", Other},
	} {
		if got := Classify(tc.text); got != tc.want {
			t.Errorf("Classify(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestResultFailure(t *testing.T) {
	for _, tc := range []struct {
		r    Result
		want Failure
	}{
		{Result{Text: "API Error: 401"}, Auth},
		{Result{Errors: []string{"Failed to authenticate"}}, Auth},
		{Result{Text: "stopped", Errors: []string{"first", "API Error: 502"}}, Transient},
		{Result{Text: "stopped"}, Other},
	} {
		if got := tc.r.Failure(); got != tc.want {
			t.Errorf("%+v Failure = %v, want %v", tc.r, got, tc.want)
		}
	}
}

func TestSessionGone(t *testing.T) {
	for _, line := range []string{
		"No conversation found with session ID: x",
		"error: no session found",
		"Session not found",
		"Could not find session x",
	} {
		if !SessionGone([]string{"starting", line}) {
			t.Errorf("SessionGone(%q) = false", line)
		}
	}
	if SessionGone([]string{"API Error: 401", "no such file"}) || SessionGone(nil) {
		t.Error("SessionGone = true for other text")
	}
}
