package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// EventBackgroundWait is the event a status file carries when the agent ended
// its own turn while subagents it started are still working, so the session is
// still busy. Antigravity reports it as a Stop with fullyIdle=false, then
// resumes when a subagent reports back. A name of its own, not "Stop", because
// readers treat Stop as a finished response.
const EventBackgroundWait = "BackgroundWait"

// StatusFile is the JSON format written to ~/.config/fleet/hooks/{session_id}.json.
type StatusFile struct {
	Status      string `json:"status"`
	SessionID   string `json:"session_id,omitempty"`
	Event       string `json:"event"`
	Timestamp   int64  `json:"ts"`
	UserPrompt  string `json:"user_prompt,omitempty"`
	PromptCount int    `json:"prompt_count,omitempty"`
	// Reason is forwarded from Claude Code's SessionEnd hook payload
	// ("clear", "logout", "prompt_input_exit", "other"). "other" combined with
	// no exit info typically means the process was killed externally.
	Reason string `json:"reason,omitempty"`
	// AgentPID is the agent process that fired this hook. It is what lets the
	// status pipeline ask whether the conversation that owns a session is still
	// running, which separates a session-id rotation (owner gone) from a nested
	// agent that inherited FLEET_INSTANCE_ID (owner alive) — a distinction no
	// amount of transcript reading can make. Omitted by handlers older than this
	// field; readers must treat 0 as "unknown", not "dead".
	//
	// It must never name a shell. Claude and Codex run the hook command through
	// one: bash and zsh exec a lone command in place, but dash (/bin/sh on
	// Debian and Ubuntu) forks, and the raw getppid() is then a shell that exits
	// with the hook. conversationSucceeds reads that as "the owner is gone" for
	// every foreign session id, so the ownership gate inverts. The handler
	// resolves past that one shell (hookAgentPID in cmd/fleet). Copilot's and
	// Antigravity's commands end in exec (nonFleetSessionGuard), so there
	// getppid() already names the agent.
	AgentPID int `json:"agent_pid,omitempty"`
	// FrontPID is set when AgentPID is a Claude background job: the process in
	// the fleet pane that is showing that job. The handler verified the pair, so
	// ownership follows it (see UpdateHookStatus). 0 for every other hook.
	FrontPID int `json:"front_pid,omitempty"`
	// PromptSessionID is the conversation the user last submitted a prompt in,
	// kept across later events. Copilot can hold several conversations in one
	// process (/new keeps the old one open), and this is how fleet tells which
	// one is in the pane.
	PromptSessionID string `json:"prompt_session_id,omitempty"`
}

// WriteStatusFile atomically writes a status file to the hooks directory.
//
// The temp file is uniquely named. Hook handlers are one-shot processes and an
// agent can fire two hooks at once (Codex requests permission per concurrent
// tool call), so a shared `<id>.json.tmp` had two processes writing the same
// path: whoever renamed second failed with ENOENT, and an interleaved write
// could be renamed into place as truncated JSON.
//
// Racing writers now each rename their own file, so every write lands intact and
// the last one wins. That does not order them: two concurrent handlers can carry
// *different* events (a PermissionRequest→waiting racing a Stop→finished), and
// nothing sequences the renames — Timestamp is Unix seconds, too coarse to break
// the tie. A stale event can therefore win and stand until the next hook. That
// was equally true of the shared-tmp scheme; don't build on an ordering nobody
// enforces.
func WriteStatusFile(hooksDir, instanceID string, sf *StatusFile) error {
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return err
	}

	data, err := json.Marshal(sf)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(hooksDir, instanceID+".*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op once the rename below succeeds

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpPath, filepath.Join(hooksDir, instanceID+".json"))
}

// ReadStatusFile reads and parses a status file.
func ReadStatusFile(path string) (*StatusFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var sf StatusFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}
