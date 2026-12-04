package hooks

import (
	"path/filepath"
	"sync"
	"testing"
)

// Two hook handlers can write the same instance's status at once (Codex fires a
// PermissionRequest per concurrent tool call). They used to share one
// `<id>.json.tmp`: the loser's rename failed with ENOENT, and an interleaved
// write could be renamed into place as truncated JSON.
func TestWriteStatusFileConcurrent(t *testing.T) {
	dir := t.TempDir()
	const instanceID = "abc12345-1783869794"
	const writers = 16

	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = WriteStatusFile(dir, instanceID, &StatusFile{
				Status:     "waiting",
				Event:      "PermissionRequest",
				SessionID:  "019f56ec-ea41-7031-85d8-d27483ddc5a5",
				UserPrompt: "do this:",
			})
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", i, err)
		}
	}

	// Whichever writer landed last, the file must be complete and parseable.
	sf, err := ReadStatusFile(filepath.Join(dir, instanceID+".json"))
	if err != nil {
		t.Fatalf("status file unreadable after concurrent writes: %v", err)
	}
	if sf.Status != "waiting" || sf.Event != "PermissionRequest" {
		t.Errorf("got status=%q event=%q, want waiting/PermissionRequest", sf.Status, sf.Event)
	}
}

func TestPromptOrigin(t *testing.T) {
	for _, tc := range []struct{ prompt, want string }{
		{`<cross-session-message from="uds:/run/user/1000/cc-socks/1.sock" from-name="orch">hi`, TurnOriginPeer},
		{"<task-notification>\n<task-id>b1</task-id>", TurnOriginTask},
		{`<agent-message from="ab63e885dcdadbdd6">\n[Subagent hand-back] report`, TurnOriginTask},
		{"please read <cross-session-message> docs", ""}, // prefix only
		{"what needs my decision?", ""},
		{"", ""},
	} {
		if got := PromptOrigin(tc.prompt); got != tc.want {
			t.Errorf("PromptOrigin(%q) = %q, want %q", tc.prompt, got, tc.want)
		}
	}
}

// A turn is agent-started only if every prompt queued into it came from an
// agent; at rest, the new prompt alone decides.
func TestNextTurnOrigin(t *testing.T) {
	const peer, task = TurnOriginPeer, TurnOriginTask
	for _, tc := range []struct {
		prev, prompt string
		midTurn      bool
		want         string
	}{
		{"", peer, false, peer},
		{peer, "", false, ""},
		{"", peer, true, ""}, // a peer message queued into the user's turn
		{peer, "", true, ""}, // the user typing into an agent's turn
		{peer, peer, true, peer},
		{peer, task, true, task},
		{task, peer, true, task},
		{task, task, false, task},
	} {
		if got := NextTurnOrigin(tc.prev, tc.prompt, tc.midTurn); got != tc.want {
			t.Errorf("NextTurnOrigin(%q, %q, midTurn=%v) = %q, want %q", tc.prev, tc.prompt, tc.midTurn, got, tc.want)
		}
	}
}
