package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/brizzai/fleet/internal/debuglog"
	"github.com/brizzai/fleet/internal/session"
)

// A session whose folder is gone — usually a worktree removed once its PR
// merged — can't be relaunched where it was: tmux would start it in $HOME.
// The session layer refuses (session.ErrProjectDirMissing) and the TUI asks
// where it should run instead, with the path picker prefilled by a guess.

// relocateGuessMsg carries the picker's prefill, computed off the Update loop.
type relocateGuessMsg struct {
	id      string
	missing string
	guess   string
}

// offerRelocation answers a launch refused because the session's folder is
// gone: it gathers the folders fleet already knows (memory only), and guesses
// off-loop which of them the session belongs in. The picker opens when the
// guess lands.
func (h *Home) offerRelocation(id string) tea.Cmd {
	s, ok := h.sessionByID[id]
	if !ok {
		return nil
	}
	missing := s.GetProjectPath()
	seen := map[string]bool{}
	var candidates []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			candidates = append(candidates, p)
		}
	}
	for repo := range h.pinnedRepos {
		add(repo)
	}
	for _, other := range h.sessions {
		if other.ID != id {
			add(other.GetProjectPath())
		}
	}
	sort.Strings(candidates) // map order must not decide a tie
	return func() tea.Msg {
		guess := guessRelocation(missing, candidates, dirExists)
		debuglog.Logger.Info("session folder gone, asking where to run it",
			"id", id, "missing", missing, "guess", guess)
		return relocateGuessMsg{id: id, missing: missing, guess: guess}
	}
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// guessRelocation picks, from folders fleet already knows, the one a session
// that ran in the now-missing folder most likely belongs in — the main
// checkout its worktree came from. Returns "" when nothing fits.
//
// Git can't answer this: the worktree is gone, and removing it also removed
// the back-pointer in the main repo. What survives is the name. Every worktree
// layout fleet produces spells the repo's folder name into the worktree's
// path — `../{{repo}}-{{name}}`, `{{repo}}.worktrees/{{name}}`,
// `~/worktrees/{{repo}}-{{name}}` — so a known folder whose name the missing
// folder or its parent is built from is the first answer (the longest name
// wins: `TelemBackend` over `telem`). Failing that, the deepest known folder
// that contains the missing one (a worktree kept inside its repo).
func guessRelocation(missing string, candidates []string, exists func(string) bool) string {
	missing = filepath.Clean(missing)
	leaf := filepath.Base(missing)
	parent := filepath.Base(filepath.Dir(missing))

	var byName, byAncestor string
	for _, c := range candidates {
		c = filepath.Clean(c)
		if c == missing || strings.HasPrefix(c, missing+string(filepath.Separator)) {
			continue
		}
		name := filepath.Base(c)
		if nameSpelledIn(name, leaf) || nameSpelledIn(name, parent) {
			if len(name) > len(filepath.Base(byName)) && exists(c) {
				byName = c
			}
			continue
		}
		if strings.HasPrefix(missing, c+string(filepath.Separator)) && len(c) > len(byAncestor) && exists(c) {
			byAncestor = c
		}
	}
	if byName != "" {
		return byName
	}
	return byAncestor
}

// nameSpelledIn reports whether a worktree folder named component was built
// from the repo name name: equal to it, or it followed by a separator.
func nameSpelledIn(name, component string) bool {
	if name == "" || name == "." || name == string(filepath.Separator) {
		return false
	}
	if component == name {
		return true
	}
	if !strings.HasPrefix(component, name) {
		return false
	}
	switch component[len(name)] {
	case '-', '.', '_':
		return true
	}
	return false
}

// handleRelocateGuess opens the picker, unless something else took the screen
// while the guess was computed — then the error says what to do instead.
func (h *Home) handleRelocateGuess(msg relocateGuessMsg) {
	s, ok := h.sessionByID[msg.id]
	if !ok {
		return
	}
	if h.modalOpen() {
		h.setError("session_dir_missing", fmt.Errorf("%q: folder %s is gone — press r on it to pick another",
			s.Title, shortenHome(msg.missing)))
		return
	}
	h.newDialog.ShowRelocate(msg.id, s.Title, msg.missing, msg.guess)
}

// handleSessionRelocate moves the session to the folder the user picked and
// relaunches it there, resuming the same conversation.
func (h *Home) handleSessionRelocate(msg sessionRelocateMsg) tea.Cmd {
	s, ok := h.sessionByID[msg.id]
	if !ok {
		return nil
	}
	from := s.GetProjectPath()
	if err := h.storage.UpdateProjectPath(s.ID, msg.path); err != nil {
		// Refuse rather than half-move: an unpersisted move would quietly put the
		// session back in the missing folder at the next fleet start.
		h.setError("session_relocate_failed", fmt.Errorf("could not move session: %w", err))
		return nil
	}
	s.SetProjectPath(msg.path)
	// The workspace it was created in is the folder that is gone; keeping its
	// name would tie this session to a worktree it no longer runs in.
	if s.WorkspaceName != "" {
		s.WorkspaceName = ""
		if err := h.storage.UpdateWorkspaceName(s.ID, ""); err != nil {
			debuglog.Logger.Error("storage: clear workspace name after move", "id", s.ID, "err", err)
		}
	}
	debuglog.Logger.Info("moved session to a new folder", "id", s.ID, "title", s.Title,
		"from", from, "to", msg.path)
	h.logAction("move session folder", s.Title, true)

	repo := session.GetRepoRoot(msg.path)
	h.setExpanded(repo, true)
	if !h.pinnedRepos[repo] {
		h.pinnedRepos[repo] = true
		if err := h.storage.PinRepo(repo); err != nil {
			debuglog.Logger.Error("failed to pin repo", "repo", repo, "err", err)
		}
	}
	h.rebuildFlatItems()
	h.setInfo(fmt.Sprintf("Moved to %s — restarting", shortenHome(msg.path)))
	return h.relaunchRelocated(s)
}

// relaunchRelocated is always a full Restart, never respawn-pane: a respawn
// keeps the pane's start directory, which is the folder that is gone. A
// suspended session is woken and attached, as Enter on it would. The account
// heal runs here too: the r that led to the picker already ran one, but a
// refused restart never relaunched on it.
func (h *Home) relaunchRelocated(s *session.Session) tea.Cmd {
	h.markSessionAccessed(s)
	h.healAccountBeforeRelaunch(s)
	if s.GetStatus() == session.StatusSuspended {
		h.attachAfterResumeID = s.ID
		h.recordStatus(s.ID, s.GetStatus(), session.StatusStarting)
		s.SetStatus(session.StatusStarting)
		h.rebuildFlatItems()
	}
	id, ag, path := s.ID, s.Agent, s.GetProjectPath()
	return func() tea.Msg {
		seedDirTrust(ag, path)
		err := s.Restart()
		if err != nil {
			debuglog.Logger.Error("restart after folder move failed", "id", id, "err", err)
		}
		return sessionRestartMsg{id: id, err: err}
	}
}

// isDirMissing reports whether a launch was refused because the session's
// folder is gone.
func isDirMissing(err error) bool {
	return errors.Is(err, session.ErrProjectDirMissing)
}
