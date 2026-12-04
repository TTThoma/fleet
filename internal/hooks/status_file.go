package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	// It must never name a shell. Claude runs the hook command through /bin/sh: bash and zsh exec a lone command in place, but dash (/bin/sh on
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
	// TurnOrigin says who started the turn this file belongs to: "" for the
	// user (or anything not recognised), TurnOriginPeer for a message from
	// another Claude session, TurnOriginTask for a background task's result.
	// Kept across the turn's later events (Stop included) and cleared by
	// SessionStart. A prompt that lands mid-turn only keeps an agent origin when
	// it is itself from an agent, so a turn the user took part in never reads as
	// agent-started. The status pass decides what a role does with it.
	TurnOrigin string `json:"turn_origin,omitempty"`
}

// Turn origins (StatusFile.TurnOrigin).
const (
	TurnOriginPeer = "peer" // another Claude session's message (SendMessage, @mention)
	TurnOriginTask = "task" // a background task or agent the session started, reporting back
)

// PromptOrigin classifies a UserPromptSubmit prompt by the envelope Claude Code
// wraps around a turn it starts itself. Prefix only: a user pasting one of these
// into the middle of a message is still the user.
func PromptOrigin(prompt string) string {
	switch {
	case strings.HasPrefix(prompt, "<cross-session-message"):
		return TurnOriginPeer
	case strings.HasPrefix(prompt, "<task-notification>"),
		strings.HasPrefix(prompt, "<agent-message"):
		// A background task's result, or a background subagent's hand-back.
		return TurnOriginTask
	}
	return ""
}

// NextTurnOrigin is the origin a status file carries after a UserPromptSubmit
// whose own origin is prompt. midTurn is true when the previous file says the
// session was still running or waiting: then the prompt was queued into a turn
// already under way, and the turn stays agent-started only if both are.
func NextTurnOrigin(prev, prompt string, midTurn bool) string {
	if !midTurn || prompt == "" {
		return prompt
	}
	switch prev {
	case "":
		return ""
	case prompt:
		return prev
	}
	// A mix of a peer message and a task result: the task's, which no role
	// rests quiet, so the turn's report is not hidden.
	return TurnOriginTask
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
