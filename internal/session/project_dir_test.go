package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The bug this guards: tmux starts a pane whose -c directory is gone in $HOME,
// so a relaunched session resumed its conversation in the home folder. Every
// launch path must refuse first — before the kill, so the session is left as
// it was. tmuxSession is nil here: reaching it would panic, which is the
// assertion that the guard runs before anything else.
func TestLaunchRefusesAMissingFolder(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "removed-worktree")
	for name, launch := range map[string]func(*Session) error{
		"Start":         (*Session).Start,
		"Restart":       (*Session).Restart,
		"RespawnClaude": (*Session).RespawnClaude,
	} {
		t.Run(name, func(t *testing.T) {
			s := &Session{ID: "aaaaaaaa-1", Title: "t", ProjectPath: gone, Status: StatusError, ClaudeSessionID: "conv-1"}
			err := launch(s)
			if !errors.Is(err, ErrProjectDirMissing) {
				t.Fatalf("err = %v, want ErrProjectDirMissing", err)
			}
			if s.Status != StatusError || s.ClaudeSessionID != "conv-1" {
				t.Errorf("refused launch changed the session: status %s, id %q", s.Status, s.ClaudeSessionID)
			}
		})
	}
}

func TestProjectDirMissingOnlyForNotExist(t *testing.T) {
	dir := t.TempDir()
	if ProjectDirMissing(dir) {
		t.Error("an existing folder read as missing")
	}
	if ProjectDirMissing("") {
		t.Error("an empty path read as missing")
	}
	if !ProjectDirMissing(filepath.Join(dir, "nope")) {
		t.Error("a missing folder read as present")
	}
}

func writeConv(t *testing.T, dir, id string, mod time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
	return p
}

// Claude keeps appending to a conversation's transcript where it already is,
// even when --resume runs from another folder (measured). So after a session
// moves, its transcript is still under the old folder's project dir, and fleet
// has to find it by id or lose status, titles and turns for that session.
func TestClaudeTranscriptPathFollowsTheConversationAcrossFolders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projects := filepath.Join(home, ".claude", "projects")
	oldFolder := "/work/repo.worktrees/feat-x"
	newFolder := t.TempDir()

	id := "conv-moved-" + filepath.Base(newFolder)
	want := writeConv(t, filepath.Join(projects, ClaudeProjectDirName(oldFolder)), id, time.Now())
	if got := ClaudeTranscriptPath(id, newFolder); got != want {
		t.Errorf("moved session's transcript = %q, want %q", got, want)
	}

	// Where the folder does name it, that wins over any other copy.
	here := writeConv(t, filepath.Join(projects, ClaudeProjectDirName(newFolder)), id, time.Now().Add(-time.Hour))
	if got := ClaudeTranscriptPath(id, newFolder); got != here {
		t.Errorf("got %q, want the transcript under the session's own folder %q", got, here)
	}
}

// A fork into another folder leaves a frozen copy under the parent's id; the
// copy still being written is the newer one.
func TestFindClaudeTranscriptByIDPrefersTheNewestCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projects := filepath.Join(home, ".claude", "projects")
	id := "conv-two-copies-" + filepath.Base(home)
	writeConv(t, filepath.Join(projects, "-old-copy"), id, time.Now().Add(-time.Hour))
	live := writeConv(t, filepath.Join(projects, "-live-copy"), id, time.Now())
	if got := ClaudeTranscriptPath(id, "/nowhere/else"); got != live {
		t.Errorf("got %q, want the newest copy %q", got, live)
	}
}

// With no copy anywhere, the answer is the path the folder names, as before —
// callers treat a missing file as "no transcript".
func TestClaudeTranscriptPathWithNoCopyKeepsTheDerivedPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	id := "conv-none-" + filepath.Base(home)
	want := filepath.Join(home, ".claude", "projects", ClaudeProjectDirName("/some/dir"), id+".jsonl")
	if got := ClaudeTranscriptPath(id, "/some/dir"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestUpdateProjectPath(t *testing.T) {
	db := openTestDB(t)
	now := time.Now().Truncate(time.Second)
	if err := db.SaveSession(&SessionRow{ID: "move1111-1700000000", Title: "M", ProjectPath: "/gone", Status: "error", CreatedAt: now, LastAccessed: now}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateProjectPath("move1111-1700000000", "/here"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].ProjectPath != "/here" {
		t.Errorf("project_path = %q, want /here", rows[0].ProjectPath)
	}
	if err := db.UpdateProjectPath("nope-1", "/x"); err == nil {
		t.Error("UpdateProjectPath on a missing session returned nil")
	}
}

// The by-id search is for conversations the session owns. A foreign id — a
// nested `claude -p` some tool ran in another folder — must still read as "no
// transcript here", or a /clear-shaped timing coincidence would adopt it.
// A moved session's own conversation, though, is found wherever it lives.
func TestRotationSearchesByIDForTheOwnerOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	here := "/work/new-folder"
	base := time.Now().Add(-time.Hour)

	owner := "owner-" + filepath.Base(home)
	foreign := "nested-" + filepath.Base(home)
	writeTranscript(t, "/work/old-worktree", owner, base, base.Add(time.Minute)) // moved: still under the old folder
	writeTranscript(t, "/elsewhere", foreign, base.Add(time.Minute+time.Second)) // handoff-close, other folder

	if v := sessionRotationVerdict(here, owner, foreign); v == rotationYes {
		t.Error("adopted a foreign conversation found in another folder")
	}

	// A /clear in the new folder: its transcript is where Claude writes now, and
	// the owner's is found by id, so the handoff is recognised.
	cleared := "cleared-" + filepath.Base(home)
	writeTranscript(t, here, cleared, base.Add(time.Minute+2*time.Second))
	if v := sessionRotationVerdict(here, owner, cleared); v != rotationYes {
		t.Errorf("verdict for a /clear after a move = %v, want rotationYes", v)
	}
}
