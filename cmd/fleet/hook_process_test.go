package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/brizzai/fleet/internal/hooks"
)

// Not a test: what the shells below run in place of the hook handler.
func TestHookAgentPIDHelper(t *testing.T) {
	if os.Getenv("FLEET_TEST_HOOK_PID") == "" {
		t.Skip("helper process")
	}
	fmt.Printf("agent=%d\n", hookAgentPID(os.Getppid()))
}

// The recorded pid must be the process that ran the hook command, never the
// shell it ran it in. The lone command is what Claude runs: dash forks for it
// (so Linux CI fails without the fix) and bash execs. The compound one makes
// every shell fork.
func TestHookAgentPIDIsNeverTheShell(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hook := "'" + exe + "' -test.run='^TestHookAgentPIDHelper$' -test.v hook-handler --fleet-hook"
	for name, command := range map[string]string{"lone": hook, "compound": hook + "; true"} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", command)
			cmd.Env = append(os.Environ(), "FLEET_TEST_HOOK_PID=1", "CLAUDE_PID=")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if want := fmt.Sprintf("agent=%d\n", os.Getpid()); !strings.Contains(string(out), want) {
				t.Errorf("want %q in:\n%s", want, out)
			}
		})
	}
}

func TestHookAgentPIDSkipsOnlyTheHookShell(t *testing.T) {
	t.Setenv("CLAUDE_PID", "")
	for _, tc := range []struct {
		name, command string
		grandparent   int
		want          int
	}{
		{"dash", "/bin/sh -c '/x/fleet' hook-handler --fleet-hook", 500, 500},
		{"login shell", "-zsh -lc '/x/fleet' hook-handler --fleet-hook", 500, 500},
		{"agent named after its version", "/x/claude/versions/2.1.333 --resume a", 500, 600},
		{"a shell not running the hook", "/bin/bash /x/agent-wrapper", 500, 600},
		{"agent whose prompt names the hook", "claude -- explain hook-handler", 500, 600},
		{"shell reparented to init", "/bin/sh -c '/x/fleet' hook-handler", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubParent(t, func(int) (int, string, bool) { return tc.grandparent, tc.command, true })
			if got := hookAgentPID(600); got != tc.want {
				t.Errorf("hookAgentPID = %d, want %d", got, tc.want)
			}
		})
	}
	stubParent(t, func(int) (int, string, bool) { return 0, "", false })
	if got := hookAgentPID(600); got != 600 {
		t.Errorf("unreadable parent: %d, want the parent itself", got)
	}
}

func stubParent(t *testing.T, f func(int) (int, string, bool)) {
	t.Helper()
	old := parentProcess
	parentProcess = f
	t.Cleanup(func() { parentProcess = old })
}

// deadPID returns the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// jobFixture is a machine where Claude's daemon was started by session "other",
// and "mine" has a pane (fleet_mine_1) whose conversation moved to job j1. The
// hook's agent is this test's parent process, the pane's is the test itself:
// both real, live pids.
type jobFixture struct {
	t        *testing.T
	sessions string
	agent    int
	front    int
}

func newJobFixture(t *testing.T) *jobFixture {
	t.Helper()
	home := t.TempDir()
	f := &jobFixture{t: t, sessions: filepath.Join(home, ".claude", "sessions"), agent: os.Getppid(), front: os.Getpid()}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("FLEET_INSTANCE_ID", "other")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_PID", strconv.Itoa(f.agent))
	t.Setenv("CLAUDE_JOB_DIR", filepath.Join(home, ".claude", "jobs", "j1"))
	if err := os.MkdirAll(f.sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	old := tmuxInstanceFor
	tmuxInstanceFor = func(name string) string {
		return map[string]string{"fleet_mine_1": "mine"}[name]
	}
	t.Cleanup(func() { tmuxInstanceFor = old })
	f.process(claudeProcess{PID: f.agent, Kind: "bg", JobID: "j1"})
	f.process(claudeProcess{PID: f.front, Kind: "interactive", ParkedJobID: "j1", Tmux: "fleet_mine_1:@80.%80"})
	return f
}

func (f *jobFixture) path(pid int) string {
	return filepath.Join(f.sessions, strconv.Itoa(pid)+".json")
}

func (f *jobFixture) process(p claudeProcess) {
	f.t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.path(p.PID), data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *jobFixture) hook(event, conversation string) {
	f.t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		f.t.Fatal(err)
	}
	fmt.Fprintf(w, `{"hook_event_name":%q,"session_id":%q,"reason":"other"}`, event, conversation)
	_ = w.Close()
	oldStdin, oldArgs := os.Stdin, os.Args
	os.Stdin, os.Args = r, []string{"fleet", "hook-handler", "--fleet-hook"}
	defer func() { os.Stdin, os.Args = oldStdin, oldArgs }()
	handleHookHandler()
}

// status returns an instance's status file, or nil when it has none.
func (f *jobFixture) status(instance string) *hooks.StatusFile {
	sf, err := hooks.ReadStatusFile(filepath.Join(hooks.GetHooksDir(), instance+".json"))
	if err != nil {
		return nil
	}
	return sf
}

func (f *jobFixture) wantNothingWritten() {
	f.t.Helper()
	for _, id := range []string{"mine", "other"} {
		if sf := f.status(id); sf != nil {
			f.t.Errorf("%s got a hook it should not have: %+v", id, sf)
		}
	}
}

// The reported bug: a job's hooks went to the session that had started Claude's
// daemon instead of the one whose pane shows the job.
func TestBackgroundJobReportsToThePaneShowingIt(t *testing.T) {
	f := newJobFixture(t)
	f.hook("UserPromptSubmit", "job-conv")
	sf := f.status("mine")
	if sf == nil || sf.Status != "running" || sf.SessionID != "job-conv" || sf.AgentPID != f.agent || sf.FrontPID != f.front {
		t.Fatalf("mine = %+v, want running from the job with both pids", sf)
	}
	if other := f.status("other"); other != nil {
		t.Errorf("the daemon's session was written too: %+v", other)
	}
}

// A Claude outside fleet started the daemon, so the job inherited no id.
func TestBackgroundJobWithNoInheritedID(t *testing.T) {
	f := newJobFixture(t)
	t.Setenv("FLEET_INSTANCE_ID", "")
	f.hook("UserPromptSubmit", "job-conv")
	if sf := f.status("mine"); sf == nil || sf.FrontPID != f.front {
		t.Fatalf("mine = %+v, want the job's hook", sf)
	}
}

// The pane still shows a job after its process stops, so that is not a crash.
// Claude has removed the job's status file by then.
func TestBackgroundJobEndingIsNotACrash(t *testing.T) {
	f := newJobFixture(t)
	f.hook("UserPromptSubmit", "job-conv")
	if err := os.Remove(f.path(f.agent)); err != nil {
		t.Fatal(err)
	}
	f.hook("SessionEnd", "job-conv")
	if sf := f.status("mine"); sf == nil || sf.Status != "finished" || sf.FrontPID != f.front {
		t.Fatalf("mine = %+v, want finished", sf)
	}
}

func TestClaudeOutsideAPaneIsDropped(t *testing.T) {
	t.Run("spare killed by the daemon", func(t *testing.T) {
		f := newJobFixture(t)
		t.Setenv("CLAUDE_JOB_DIR", "")
		_ = os.Remove(f.path(f.agent))
		f.hook("SessionStart", "spare")
		f.hook("SessionEnd", "spare")
		f.wantNothingWritten()
	})
	t.Run("job no pane shows", func(t *testing.T) {
		f := newJobFixture(t)
		_ = os.Remove(f.path(f.front))
		f.hook("Stop", "job-conv")
		f.wantNothingWritten()
	})
	t.Run("job whose pane process died", func(t *testing.T) {
		f := newJobFixture(t)
		_ = os.Remove(f.path(f.front))
		f.process(claudeProcess{PID: deadPID(t), Kind: "interactive", ParkedJobID: "j1", Tmux: "fleet_mine_1:@80.%80"})
		f.hook("Stop", "job-conv")
		f.wantNothingWritten()
	})
	t.Run("job shown in a pane that is not fleet's", func(t *testing.T) {
		f := newJobFixture(t)
		f.process(claudeProcess{PID: f.front, Kind: "interactive", ParkedJobID: "j1", Tmux: "work:@1.%1"})
		f.hook("Stop", "job-conv")
		f.wantNothingWritten()
	})
	// A nested claude inherits the job dir and reads kind "interactive".
	t.Run("claude -p inside a job", func(t *testing.T) {
		f := newJobFixture(t)
		f.process(claudeProcess{PID: f.agent, Kind: "interactive"})
		f.hook("Stop", "nested")
		f.wantNothingWritten()
	})
}

// With its status file gone, a nested claude's SessionEnd looks like the job's
// own. It must not end the job's turn.
func TestNestedClaudeEndingInsideAJobIsDropped(t *testing.T) {
	f := newJobFixture(t)
	f.hook("UserPromptSubmit", "job-conv")
	_ = os.Remove(f.path(f.agent))
	f.hook("SessionEnd", "nested")
	if sf := f.status("mine"); sf.Status != "running" || sf.SessionID != "job-conv" {
		t.Fatalf("mine = %+v, want the job's running hook untouched", sf)
	}
}

// Everything else keeps the inherited id, whatever Claude's files say.
func TestHooksThatAreNeverRerouted(t *testing.T) {
	t.Run("claude in a pane", func(t *testing.T) {
		f := newJobFixture(t)
		t.Setenv("TMUX_PANE", "%3")
		f.hook("Stop", "c")
		if sf := f.status("other"); sf == nil || sf.FrontPID != 0 {
			t.Fatalf("other = %+v, want its own hook", sf)
		}
	})
	t.Run("another agent with no tmux, inheriting CLAUDE_PID", func(t *testing.T) {
		f := newJobFixture(t)
		t.Setenv("CLAUDE_PID", strconv.Itoa(f.front))
		f.hook("Stop", "codex")
		if f.status("other") == nil {
			t.Fatal("a non-Claude hook was dropped")
		}
	})
	t.Run("pane whose shell unsets TMUX_PANE", func(t *testing.T) {
		f := newJobFixture(t)
		t.Setenv("CLAUDE_JOB_DIR", "")
		f.process(claudeProcess{PID: f.agent, Kind: "interactive"})
		f.hook("Stop", "c")
		if f.status("other") == nil {
			t.Fatal("an interactive Claude's hook was dropped")
		}
	})
}

// Closing the pane reports the conversation id from before the move. Keeping
// the job's is what makes a restart resume the work done since.
func TestPaneExitKeepsTheJobsConversation(t *testing.T) {
	f := newJobFixture(t)
	if err := hooks.WriteStatusFile(hooks.GetHooksDir(), "mine", &hooks.StatusFile{
		Status: "finished", SessionID: "job-conv", Event: "Stop", AgentPID: f.front, FrontPID: f.agent,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_INSTANCE_ID", "mine")
	t.Setenv("TMUX_PANE", "%80")
	f.hook("SessionEnd", "before-the-move")
	if sf := f.status("mine"); sf.Status != "dead" || sf.SessionID != "job-conv" || sf.FrontPID != 0 {
		t.Fatalf("mine = %+v, want dead on the job's conversation", sf)
	}
}

// A SessionEnd can outlive its Claude; the shell's new parent is not the agent.
func TestSessionEndAfterClaudeExitedRecordsClaude(t *testing.T) {
	f := newJobFixture(t)
	gone := deadPID(t)
	t.Setenv("TMUX_PANE", "%80")
	t.Setenv("CLAUDE_PID", strconv.Itoa(gone))
	f.hook("SessionEnd", "c")
	if sf := f.status("other"); sf == nil || sf.AgentPID != gone {
		t.Fatalf("other = %+v, want agent pid %d", sf, gone)
	}
	f.hook("Stop", "c")
	if sf := f.status("other"); sf.AgentPID != 0 {
		t.Errorf("Stop recorded pid %d, want 0: only SessionEnd may trust a CLAUDE_PID that didn't run the hook", sf.AgentPID)
	}
}
