package review

import (
	"context"
	_ "embed" // for prompt.md
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/slackx"
)

// DefaultTimeout is how long claude gets when Service.Timeout is zero.
const DefaultTimeout = 15 * time.Minute

// reviewPrompt is one line: a windows .cmd shim would cut an argument at its
// first newline.
//
//go:embed prompt.md
var reviewPrompt string

var (
	_ home.Poster    = (*Service)(nil)
	_ slackx.Handler = (*Service)(nil)
)

// job is one review in the background.
type job struct {
	cancel context.CancelFunc
	done   chan struct{} // closed once the job has finished and cleaned up
}

// run reviews pr and records the outcome on item id.
func (s *Service) run(ctx context.Context, j *job, id string, pr PR) {
	defer close(j.done)
	defer j.cancel()
	draft, err := s.review(ctx, pr)
	if s.record(ctx, id, draft, err) {
		s.notify()
	}
}

// record stores a review's outcome and reports whether the item changed. A
// stopped review records nothing, because home moves the item itself after Stop.
// The lock keeps that check and the writes on one side of Stop.
func (s *Service) record(ctx context.Context, id, draft string, failed error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	// There is no failed state: a failed review ends cancelled, with the reason
	// in its note.
	note, to := "", inbox.StateDraftReady
	if failed != nil {
		s.logf("review: %s: %v", id, failed)
		draft, note, to = "", "review failed: "+failed.Error(), inbox.StateCancelled
	}
	if err := s.Inbox.SetDraft(id, draft, note); err != nil {
		s.logf("review: %v", err)
		return false
	}
	if err := s.Inbox.Transition(id, to); err != nil {
		s.logf("review: %v", err)
	}
	return true
}

// review runs a fresh claude on a throwaway checkout of pr and returns what it
// found. The checkout is removed before it returns.
func (s *Service) review(ctx context.Context, pr PR) (string, error) {
	gh, err := s.lookPath("gh")
	if err != nil {
		return "", err
	}
	claude, err := s.lookPath("claude")
	if err != nil {
		return "", err
	}

	tmp, err := os.MkdirTemp(s.TempBase, "veganizer-review-*")
	if err != nil {
		return "", fmt.Errorf("make a checkout dir: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(tmp); err != nil {
			s.logf("review: remove checkout: %v", err)
		}
	}()

	clone := Cmd{Name: gh, Args: []string{"repo", "clone", pr.Owner + "/" + pr.Repo, tmp, "--", "--depth=50"}}
	if _, err := s.Runner.Run(ctx, clone); err != nil {
		return "", fmt.Errorf("gh repo clone: %w", err)
	}
	checkout := Cmd{Name: gh, Args: []string{"pr", "checkout", strconv.Itoa(pr.Number)}, Dir: tmp}
	if _, err := s.Runner.Run(ctx, checkout); err != nil {
		return "", fmt.Errorf("gh pr checkout: %w", err)
	}

	// Claude has no shell, so what it needs from gh is saved in the checkout. The
	// pull request may ship its own .veganizer, even as a symlink out of the
	// checkout, so that is removed before anything is written there.
	saved := filepath.Join(tmp, ".veganizer")
	if err := os.RemoveAll(saved); err != nil {
		return "", fmt.Errorf("clear .veganizer: %w", err)
	}
	if err := os.Mkdir(saved, 0o700); err != nil {
		return "", fmt.Errorf("make .veganizer: %w", err)
	}
	number := strconv.Itoa(pr.Number)
	for _, f := range []struct {
		name string
		args []string
	}{
		{"pr.diff", []string{"pr", "diff", number}},
		{"pr.json", []string{"pr", "view", number, "--json", "title,body,baseRefName,headRefName"}},
	} {
		out, err := s.Runner.Run(ctx, Cmd{Name: gh, Args: f.args, Dir: tmp})
		if err != nil {
			return "", fmt.Errorf("gh pr %s: %w", f.args[1], err)
		}
		if err := os.WriteFile(filepath.Join(saved, f.name), out, 0o600); err != nil {
			return "", fmt.Errorf("save %s: %w", f.name, err)
		}
	}

	timeout := s.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	claudeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Always a new session: never --resume or --continue. The checkout is someone
	// else's code: no settings load, so its hooks don't run and no allow rule of
	// the user's own widens the reads. --tools leaves claude only tools that read;
	// --allowedTools pre-approves them only inside Dir, the checkout. The empty
	// settings value is joined on with =, as an empty argument of its own can
	// vanish through a .cmd file.
	out, err := s.Runner.Run(claudeCtx, Cmd{
		Name: claude,
		Args: []string{
			"-p", strings.TrimSpace(reviewPrompt),
			"--output-format", "json",
			"--append-system-prompt", s.Personas.For(s.ChannelID).Instruction,
			"--setting-sources=",
			"--strict-mcp-config",
			"--tools", "Read,Grep,Glob",
			"--allowedTools", "Read(./**)", "Grep(./**)", "Glob(./**)",
			"--permission-mode", "default",
		},
		Dir: tmp,
	})
	if err != nil {
		if errors.Is(claudeCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("review timed out after %s", timeout)
		}
		return "", fmt.Errorf("claude: %w", err)
	}

	var reply struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return "", fmt.Errorf("read claude's output: %w", err)
	}
	if strings.TrimSpace(reply.Result) == "" {
		return "", errors.New("claude returned no result")
	}
	return reply.Result, nil
}

func (s *Service) lookPath(name string) (string, error) {
	path, err := s.Runner.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found on PATH", name)
	}
	return path, nil
}

// Post sends an approved review as a thread reply under the pull request's post.
func (s *Service) Post(ctx context.Context, p home.Post) error {
	s.mu.Lock()
	pr, ok := s.prs[p.Item.ID]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("don't know the pr post for %s", p.Item.ID)
	}
	_, _, err := s.API.PostMessageContext(ctx, pr.Channel,
		slack.MsgOptionText(p.Text, false),
		slack.MsgOptionTS(pr.ThreadTS),
		slack.MsgOptionUsername(p.Persona.Name),
		slack.MsgOptionIconEmoji(p.Persona.IconEmoji),
	)
	return err
}

// Redraft always fails: home offers no redraft for a review.
func (s *Service) Redraft(_ context.Context, it inbox.Item, _ string) error {
	return fmt.Errorf("%s: a review can't be redrafted", it.ID)
}

// Stop cancels the item's review and waits for it to end. An item with no review
// running, as after a restart, has nothing to stop.
func (s *Service) Stop(ctx context.Context, it inbox.Item) error {
	s.mu.Lock()
	j := s.jobs[it.ID]
	if j != nil {
		j.cancel()
	}
	s.mu.Unlock()
	if j == nil {
		return nil
	}
	select {
	case <-j.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
