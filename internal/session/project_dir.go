package session

import (
	"errors"
	"fmt"
	"os"
)

// ErrProjectDirMissing is returned by Start, Restart and RespawnClaude when the
// session's folder no longer exists — typically a git worktree removed after
// its PR merged. Callers match it with errors.Is; the wrapped message names
// the missing path.
//
// The launch has to refuse rather than proceed, because tmux does not: given a
// `-c` directory that is gone, `new-session` silently starts the pane in $HOME
// (and respawn-pane reuses the pane's own, equally gone, start directory). The
// agent then resumes its conversation in the home folder — Claude opens on its
// "Trust this folder? This is your home folder" prompt, and a session whose
// user picks "No" drops to a dead pane.
var ErrProjectDirMissing = errors.New("session folder no longer exists")

// ProjectDirMissing reports whether path definitely does not exist. Only a
// not-exist answer counts: a permission error or an unreachable mount is not
// evidence the folder is gone, and refusing a launch over one would strand a
// session that would have started fine.
func ProjectDirMissing(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

// checkProjectDir is the guard every launch path runs first, before it kills,
// clears or marks anything, so a refused relaunch leaves the session exactly
// as it was.
func (s *Session) checkProjectDir() error {
	path := s.GetProjectPath()
	if ProjectDirMissing(path) {
		return fmt.Errorf("%w: %s", ErrProjectDirMissing, path)
	}
	return nil
}

// GetProjectPath returns the session's folder under the lock, for readers that
// may run while SetProjectPath moves it.
func (s *Session) GetProjectPath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ProjectPath
}

// SetProjectPath moves the session to another folder. The next launch starts
// there; nothing running is touched. Used when the old folder is gone and the
// user picked a new one. The conversation stays the same: the agent resumes it
// by id. For Claude that was measured — `--resume` works from another folder
// and keeps appending to the transcript where it already is, which
// ClaudeTranscriptPath finds by id once the folder no longer names it. The
// other agents also resume by an id, untested from a different folder.
func (s *Session) SetProjectPath(path string) {
	s.mu.Lock()
	s.ProjectPath = path
	s.mu.Unlock()
}
