package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/brizzai/fleet/internal/hooks"
	"github.com/brizzai/fleet/internal/proc"
	"github.com/brizzai/fleet/internal/tmux"
)

// Which process fired a hook, and which fleet session it speaks for. Neither
// can be read straight off the environment: the parent may be a shell, and a
// Claude background job inherits the FLEET_INSTANCE_ID of whichever session
// happened to start Claude's daemon.

// Seams for tests.
var (
	parentProcess   = proc.Parent
	tmuxInstanceFor = func(tmuxSession string) string {
		return tmux.SessionEnv(tmuxSession, "FLEET_INSTANCE_ID")
	}
)

// claudeEnvPID is the pid Claude puts in its hooks' environment, or 0. Claude
// sets its own over any inherited value, but a codex or opencode run as one of
// its tools inherits it, so on its own it doesn't say who fired this hook.
func claudeEnvPID() int {
	pid, err := strconv.Atoi(os.Getenv("CLAUDE_PID"))
	if err != nil || pid <= 1 {
		return 0
	}
	return pid
}

// hookAgentPID returns the agent process behind this hook: our parent, or the
// parent's parent when our parent is the shell the agent ran the hook command
// in. Claude and Codex run it as `sh -c "<command>"`. bash and zsh exec a lone
// command in place, but dash (/bin/sh on Debian and Ubuntu) forks, so there
// getppid() names a shell that exits with the hook. 0 means unknown.
func hookAgentPID(ppid int) int {
	if ppid == claudeEnvPID() {
		return ppid // the common case on macOS, where the lookup forks ps
	}
	grandparent, command, ok := parentProcess(ppid)
	if !ok || !isHookShell(command) {
		return ppid
	}
	if grandparent <= 1 {
		return 0 // the agent is gone and its shell was reparented
	}
	return grandparent
}

// isHookShell reports whether command is a shell running fleet's hook command,
// as opposed to an agent or a shell of any other kind.
func isHookShell(command string) bool {
	argv0, rest, _ := strings.Cut(command, " ")
	name := filepath.Base(argv0)
	return (name == "dash" || tmux.IsShellCommand(name)) && strings.Contains(rest, "hook-handler")
}

// claudeProcess is the part of Claude's <config dir>/sessions/<pid>.json that
// says where a process runs.
type claudeProcess struct {
	PID         int    `json:"pid"`
	Kind        string `json:"kind"`        // "interactive" (also `claude -p`) or "bg"
	JobID       string `json:"jobId"`       // the background job this process runs
	ParkedJobID string `json:"parkedJobId"` // the job this pane's conversation moved to
	Tmux        string `json:"tmux"`        // "<session>:@<window>.%<pane>"
	UpdatedAt   int64  `json:"updatedAt"`
}

func readClaudeProcess(path string) (claudeProcess, bool) {
	var p claudeProcess
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &p) != nil {
		return claudeProcess{}, false
	}
	return p, true
}

// claudeHookRoute is who a Claude hook speaks for.
type claudeHookRoute struct {
	instanceID string // "" drops the hook
	frontPID   int    // >0: a background job shown in the pane of this process
}

// routeClaudeHook decides which fleet session a hook belongs to.
//
// Claude can move a conversation out of its pane into a background job (/bg).
// The job is a child of Claude's daemon, one per machine, whose environment —
// FLEET_INSTANCE_ID included — is that of whichever session started it. So a
// job's inherited id names an unrelated session, and so does that of the spare
// processes the daemon keeps warm and kills. Two sessions swapped statuses this
// way, and a killed spare's SessionEnd showed a live one as crashed.
//
// What does name the right session is the process left in the pane: its status
// file carries parkedJobId and its tmux session. A job no fleet pane is parked
// on has no row to report to, and its hooks are dropped.
//
// Only a hook Claude itself fired (CLAUDE_PID is the process that ran us) from
// outside tmux is ever rerouted or dropped. Every other agent, and everything
// running in a pane, keeps the inherited id.
func routeClaudeHook(instanceID, event, conversation string, agentPID int) claudeHookRoute {
	inherited := claudeHookRoute{instanceID: instanceID}
	if os.Getenv("TMUX_PANE") != "" || agentPID <= 0 || agentPID != claudeEnvPID() {
		return inherited
	}
	dir := filepath.Join(hooks.GetClaudeConfigDir(), "sessions")
	self, known := readClaudeProcess(filepath.Join(dir, strconv.Itoa(agentPID)+".json"))
	jobDir := os.Getenv("CLAUDE_JOB_DIR")
	// A pane whose shell unsets TMUX_PANE. The job dir is what tells it from a
	// `claude -p` run inside a job, which also reads "interactive".
	if known && self.Kind == "interactive" && jobDir == "" {
		return inherited
	}

	jobID := ""
	switch {
	case known && self.Kind == "bg":
		jobID = self.JobID
	case !known && event == "SessionEnd" && jobDir != "":
		// Claude removes the file before its SessionEnd hook runs. Checked
		// against the target's last hook below, since a nested `claude -p`
		// inherits the job dir too.
		jobID = filepath.Base(jobDir)
	}
	front, ok := claudeParkedOn(dir, jobID)
	if !ok {
		return claudeHookRoute{}
	}
	target := tmuxInstanceFor(tmuxSessionOf(front.Tmux))
	if target == "" {
		return claudeHookRoute{}
	}
	if !known {
		last, err := hooks.ReadStatusFile(filepath.Join(hooks.GetHooksDir(), target+".json"))
		if err != nil || last.FrontPID != front.PID || last.AgentPID != agentPID || last.SessionID != conversation {
			return claudeHookRoute{}
		}
	}
	return claudeHookRoute{instanceID: target, frontPID: front.PID}
}

// claudeParkedOn finds the live process in a fleet pane whose conversation
// moved to jobID, the most recently updated if there are several.
func claudeParkedOn(dir, jobID string) (claudeProcess, bool) {
	var best claudeProcess
	if jobID == "" {
		return best, false
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, path := range paths {
		p, ok := readClaudeProcess(path)
		if !ok || p.ParkedJobID != jobID || !strings.HasPrefix(p.Tmux, tmux.SessionPrefix) || !proc.Alive(p.PID) {
			continue
		}
		if best.PID == 0 || p.UpdatedAt > best.UpdatedAt {
			best = p
		}
	}
	return best, best.PID > 0
}

// tmuxSessionOf cuts Claude's "<session>:@<window>.%<pane>" to the session name
// (which tmux never lets contain a colon).
func tmuxSessionOf(target string) string {
	name, _, _ := strings.Cut(target, ":")
	return name
}
