package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/brizzai/fleet/internal/agent"
	"github.com/brizzai/fleet/internal/analytics"
	"github.com/brizzai/fleet/internal/config"
	"github.com/brizzai/fleet/internal/session"
)

func TestGuessRelocation(t *testing.T) {
	all := func(string) bool { return true }
	cases := []struct {
		name       string
		missing    string
		candidates []string
		want       string
	}{
		{"shared .worktrees dir, repo name leads the leaf",
			"/r/telem/.worktrees/TelemBackend-1837-coresignal",
			[]string{"/r/telem", "/r/telem/TelemBackend", "/r/telem/TelemControlPlane", "/r/telem/.worktrees/TelemBackend-1863-r1"},
			"/r/telem/TelemBackend"},
		{"default sibling layout",
			"/r/fleet-feat-x",
			[]string{"/r/fleet", "/r/other"},
			"/r/fleet"},
		{"repo.worktrees layout names the repo in the parent",
			"/r/fleet.worktrees/feat-x",
			[]string{"/r/fleet", "/r/fleet-docs"},
			"/r/fleet"},
		{"the longer repo name wins",
			"/r/telem-backend-fix",
			[]string{"/r/telem", "/r/telem-backend"},
			"/r/telem-backend"},
		{"worktree kept inside its repo: deepest containing folder",
			"/r/telem/TelemBackend/.worktrees/1308-fetch",
			[]string{"/r/telem", "/r/telem/TelemBackend"},
			"/r/telem/TelemBackend"},
		{"a prefix that isn't a whole name does not count",
			"/r/fleetwood-x",
			[]string{"/r/fleet"},
			""},
		{"nothing known",
			"/r/a-b",
			nil,
			""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := guessRelocation(c.missing, c.candidates, all); got != c.want {
				t.Errorf("guess = %q, want %q", got, c.want)
			}
		})
	}

	// A candidate that is itself gone is never offered — the other session from
	// the same removed worktree shows up as a candidate otherwise.
	exists := func(p string) bool { return p != "/r/telem/TelemBackend" }
	if got := guessRelocation("/r/telem/.worktrees/TelemBackend-1", []string{"/r/telem/TelemBackend"}, exists); got != "" {
		t.Errorf("offered a missing folder: %q", got)
	}
}

func relocateHome(t *testing.T) (*Home, *session.Session, string) {
	t.Helper()
	storage, err := session.Open(filepath.Join(t.TempDir(), "relocate.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { storage.Close() })
	h := NewHome(storage, &config.Config{TickIntervalSec: 2}, "test", analytics.Identity{})
	h.width, h.height = 120, 40
	h.newDialog.SetSize(120, 40)

	root := t.TempDir()
	repo := filepath.Join(root, "fleet")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	s := session.NewSession("feat x", filepath.Join(root, "fleet-feat-x"))
	s.Agent = agent.Claude
	s.SetStatus(session.StatusError)
	other := session.NewSession("main", repo)
	for _, x := range []*session.Session{s, other} {
		if err := storage.SaveSession(x.ToRow()); err != nil {
			t.Fatalf("save: %v", err)
		}
	}
	h.sessions = []*session.Session{s, other}
	h.rebuildSessionMap()
	h.flatItems = []SidebarItem{sessionRow(s), sessionRow(other)}
	return h, s, repo
}

// A refused launch opens the folder picker for that session, prefilled with
// the checkout its worktree came from.
func TestDirMissingRestartOpensThePrefilledPicker(t *testing.T) {
	h, s, repo := relocateHome(t)
	err := fmt.Errorf("%w: %s", session.ErrProjectDirMissing, s.ProjectPath)
	_, cmd := h.Update(sessionRestartMsg{id: s.ID, err: err})
	if cmd == nil {
		t.Fatal("no follow-up command for a missing folder")
	}
	guess, ok := cmd().(relocateGuessMsg)
	if !ok {
		t.Fatalf("follow-up produced %T, want relocateGuessMsg", cmd())
	}
	if guess.guess != repo {
		t.Errorf("guess = %q, want %q", guess.guess, repo)
	}
	h.Update(guess)
	if h.newDialog.RelocatingID() != s.ID {
		t.Fatalf("picker not open for the session (relocating %q)", h.newDialog.RelocatingID())
	}
	if got := h.newDialog.pathInput.Value(); got != shortenHome(repo) {
		t.Errorf("prefill = %q, want %q", got, shortenHome(repo))
	}
}

// Picking a folder moves the session there — in memory and on disk — before the
// relaunch, so a fleet restart can't put it back in the missing folder.
func TestPickingAFolderMovesTheSession(t *testing.T) {
	h, s, repo := relocateHome(t)
	h.newDialog.ShowRelocate(s.ID, s.Title, s.ProjectPath, repo)
	_, cmd := h.newDialog.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter on an existing folder did nothing")
	}
	msg, ok := cmd().(sessionRelocateMsg)
	if !ok || msg.id != s.ID || msg.path != repo {
		t.Fatalf("enter produced %#v, want sessionRelocateMsg{%s, %s}", cmd(), s.ID, repo)
	}

	// The relaunch itself needs tmux; the move is what's asserted here.
	if relaunch := h.handleSessionRelocate(msg); relaunch == nil {
		t.Error("no relaunch after the move")
	}
	if s.GetProjectPath() != repo {
		t.Errorf("in-memory path = %q, want %q", s.GetProjectPath(), repo)
	}
	rows, err := h.storage.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == s.ID && r.ProjectPath != repo {
			t.Errorf("stored path = %q, want %q", r.ProjectPath, repo)
		}
	}
}

// The picker refuses a folder that doesn't exist, as the new-session one does.
func TestRelocatePickerRefusesAMissingFolder(t *testing.T) {
	h, s, _ := relocateHome(t)
	h.newDialog.ShowRelocate(s.ID, s.Title, s.ProjectPath, s.ProjectPath)
	if _, cmd := h.newDialog.Update(tea.KeyPressMsg{Code: tea.KeyEnter}); cmd != nil {
		t.Errorf("enter on a missing folder produced %T", cmd())
	}
	if h.newDialog.err == "" {
		t.Error("no error shown for a missing folder")
	}
}

// A resume refused for a missing folder returns the row to suspended instead of
// stranding it in starting, and does not attach.
func TestDirMissingResumeStaysSuspended(t *testing.T) {
	h, s, _ := relocateHome(t)
	h.attachAfterResumeID = s.ID
	s.SetStatus(session.StatusStarting)
	err := fmt.Errorf("%w: %s", session.ErrProjectDirMissing, s.ProjectPath)
	h.Update(sessionRestartMsg{id: s.ID, err: err})
	if s.GetStatus() != session.StatusSuspended {
		t.Errorf("status = %s, want suspended", s.GetStatus())
	}
	if h.attachAfterResumeID != "" {
		t.Error("still waiting to attach a session that never launched")
	}
}
