package session

import (
	"os"
	"testing"
	"time"
)

// The conversation moves pane → job → pane while both processes live, so the
// process check alone would reject each move as a nested agent.
func TestOwnershipFollowsABackgroundJobAndBack(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pane, job := os.Getpid(), os.Getppid()
	s := &Session{ID: "x", ProjectPath: t.TempDir(), Status: StatusRunning}
	now := time.Now()
	s.UpdateHookStatus(&HookStatus{Status: "finished", SessionID: "pane-conv", AgentPID: pane, UpdatedAt: now}, true)

	// false: the handoff needs no transcript reads, so the UI path takes it too.
	s.UpdateHookStatus(&HookStatus{Status: "running", SessionID: "job-conv", AgentPID: job, FrontPID: pane, UpdatedAt: now.Add(time.Second)}, false)
	if s.GetHookStatus() != "running" || s.ClaudeSessionID != "job-conv" {
		t.Fatalf("job not followed: hook=%q conversation=%q", s.GetHookStatus(), s.ClaudeSessionID)
	}

	// A nested agent is still a nested agent while the job owns the session.
	for range rotationUndecidedRetryCap + 2 {
		s.UpdateHookStatus(&HookStatus{Status: "dead", SessionID: "nested", AgentPID: 1, UpdatedAt: now.Add(2 * time.Second)}, true)
	}
	if s.GetHookStatus() != "running" || s.ClaudeSessionID != "job-conv" {
		t.Fatalf("nested agent adopted: hook=%q conversation=%q", s.GetHookStatus(), s.ClaudeSessionID)
	}

	s.UpdateHookStatus(&HookStatus{Status: "finished", SessionID: "back", AgentPID: pane, UpdatedAt: now.Add(3 * time.Second)}, false)
	if s.GetHookStatus() != "finished" || s.ClaudeSessionID != "back" {
		t.Fatalf("return to the pane not followed: hook=%q conversation=%q", s.GetHookStatus(), s.ClaudeSessionID)
	}
	if s.ownerFrontPID != 0 {
		t.Errorf("ownerFrontPID = %d after the return, want 0", s.ownerFrontPID)
	}
}

// A relaunch kills the pane's process, not the job: neither that process's
// SessionEnd nor a late hook from the job may land on the new agent.
func TestRelaunchWithABackgroundJobDropsLateHooks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pane, job := os.Getpid(), os.Getppid()
	s := &Session{ID: "x", ProjectPath: t.TempDir(), Status: StatusRunning}
	s.UpdateHookStatus(&HookStatus{Status: "running", SessionID: "job-conv", AgentPID: job, FrontPID: pane, UpdatedAt: time.Now()}, true)
	s.clearHookState()

	s.UpdateHookStatus(&HookStatus{Status: "dead", SessionID: "pane-conv", AgentPID: pane, UpdatedAt: time.Now()}, true)
	s.UpdateHookStatus(&HookStatus{Status: "running", SessionID: "job-conv", AgentPID: job, FrontPID: pane, UpdatedAt: time.Now()}, true)
	if got := s.GetHookStatus(); got != "" {
		t.Errorf("hook = %q after the relaunch, want none", got)
	}
}
