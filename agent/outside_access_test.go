package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/internal/workspacepath"
)

func outsideCall(id, name string, args any) agentToolCall {
	call := workspaceCall(name, args)
	call.ID = id
	return call
}

func TestFileToolsRefuseHardLinksToOutsideFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hard link counts aren't read on Windows")
	}
	root, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(root, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	result := runAgentTool(workspaceCall("read_file_contents", map[string]any{"relative_path": "linked.txt"}), root, 4096)
	if result.Success || !strings.Contains(result.Error, "hard links") {
		t.Fatalf("hard link read = %+v", result)
	}
	search := runAgentTool(workspaceCall("search_files", map[string]any{"relative_path": ".", "query": "hunter2"}), root, 4096)
	if !search.Success || strings.Contains(mustJSON(t, search), "linked.txt") {
		t.Fatalf("search read a hard link: %+v", search)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOutsideAccessNeedsAReviewedGrant(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	workspace := t.TempDir()
	outside := workspacepath.CanonicalPath(t.TempDir())
	target := filepath.Join(outside, "notes.txt")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	var reviewed []outsideRequest
	allow := true
	access := newOutsideAccess("Update the notes in the sibling project", workspacepath.CanonicalPath(workspace), nil,
		func(_ context.Context, task string, request outsideRequest) (outsideDecision, error) {
			reviewed = append(reviewed, request)
			return outsideDecision{Allow: allow, Reason: "fits the task"}, nil
		})
	var events []string
	options := RunOptions{Events: func(event AgentEvent) error {
		if event.Type == "review" {
			events = append(events, event.Data)
		}
		return nil
	}}
	write := func() agentToolResult {
		return runFileTool(context.Background(), workspaceCall("write_to_file", map[string]any{
			"relative_path": target, "content": "new",
		}), workspace, 4096, access)
	}

	if result := write(); result.Success || !strings.Contains(result.Error, requestOutsideAccessTool) {
		t.Fatalf("ungranted write = %+v", result)
	}
	request := func(id, path, level string) agentToolResult {
		result, err := access.handle(context.Background(), outsideCall(id, requestOutsideAccessTool, map[string]any{
			"path": path, "access": level, "reason": "the task asks to update these notes",
		}), options)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	if result := request("read-1", outside, "read"); !result.Success {
		t.Fatalf("read grant = %+v", result)
	}
	if result := runFileTool(context.Background(), workspaceCall("read_file_contents", map[string]any{"relative_path": target}), workspace, 4096, access); result.Result != "old" {
		t.Fatalf("granted read = %+v", result)
	}
	if result := write(); result.Success || !strings.Contains(result.Error, "reading only") {
		t.Fatalf("write with a read grant = %+v", result)
	}

	allow = false
	if result := request("write-1", outside, "write"); result.Success || !strings.Contains(result.Error, "Denied") {
		t.Fatalf("denied write grant = %+v", result)
	}
	allow = true
	granted := request("write-2", outside, "write")
	if !granted.Success {
		t.Fatalf("write grant = %+v", granted)
	}
	if result := write(); !result.Success {
		t.Fatalf("granted write = %+v", result)
	}
	if data, _ := os.ReadFile(target); string(data) != "new" {
		t.Fatalf("file = %q", data)
	}

	home, err := os.UserHomeDir()
	if err == nil {
		before := len(reviewed)
		if result := request("ssh", filepath.Join(home, ".ssh"), "read"); result.Success {
			t.Fatalf("credentials granted: %+v", result)
		}
		if result := request("local-bin", filepath.Join(home, ".local", "bin", "pearl"), "write"); result.Success {
			t.Fatalf("user binary directory write granted: %+v", result)
		}
		if len(reviewed) != before {
			t.Fatal("a denied path reached the reviewer")
		}
	}
	if len(events) < 4 || !strings.HasPrefix(events[0], "Allowed read access to "+outside) {
		t.Fatalf("review events = %q", events)
	}

	content, _ := json.Marshal(granted)
	resumed := newOutsideAccess("", workspacepath.CanonicalPath(workspace), []agentMessage{
		{Role: "tool", Name: requestOutsideAccessTool, Content: string(content)},
	}, nil)
	if result := runFileTool(context.Background(), workspaceCall("write_to_file", map[string]any{
		"relative_path": target, "content": "resumed",
	}), workspace, 4096, resumed); !result.Success {
		t.Fatalf("grant was not restored from the transcript: %+v", result)
	}
}

func TestAbsolutePathsInsideTheWorkspaceStillWork(t *testing.T) {
	workspace := workspacepath.CanonicalPath(t.TempDir())
	if err := os.WriteFile(filepath.Join(workspace, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := runFileTool(context.Background(), workspaceCall("read_file_contents", map[string]any{
		"relative_path": filepath.Join(workspace, "a.txt"),
	}), workspace, 4096, nil)
	if result.Result != "hello" {
		t.Fatalf("absolute workspace path = %+v", result)
	}
	escape := runFileTool(context.Background(), workspaceCall("read_file_contents", map[string]any{
		"relative_path": filepath.Join(workspace, "..", "elsewhere.txt"),
	}), workspace, 4096, nil)
	if escape.Success {
		t.Fatalf("escape accepted: %+v", escape)
	}
}

func TestOutsideAccessPolicyComesFromUserSettings(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	if policy := outsideAccessPolicy(); policy != OutsideAccessReview {
		t.Fatalf("default policy = %q", policy)
	}
	if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(`{"outside_access":"deny"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	access := newOutsideAccess("task", t.TempDir(), nil, func(context.Context, string, outsideRequest) (outsideDecision, error) {
		t.Fatal("reviewer called while outside access is off")
		return outsideDecision{}, nil
	})
	result, err := access.handle(context.Background(), outsideCall("1", requestOutsideAccessTool, map[string]any{
		"path": t.TempDir(), "access": "read", "reason": "need to read the other project",
	}), RunOptions{})
	if err != nil || result.Success || !strings.Contains(result.Error, "turned off") {
		t.Fatalf("deny policy result = %+v, %v", result, err)
	}
}

func TestReviewerRepliesMustStartWithAVerdict(t *testing.T) {
	for reply, allow := range map[string]bool{
		"ALLOW\nThe task names this folder.": true,
		"**ALLOW** fits":                     true,
		"DENY\nUnrelated to the task.":       false,
		"Sure, that seems fine":              false,
		"ALLOWED? No":                        false,
		"ALLOWANCE exceeded":                 false,
		"DENYING":                            false,
		"ALLOW? NO":                          false,
		"":                                   false,
	} {
		if decision := parseOutsideDecision(reply); decision.Allow != allow {
			t.Errorf("parseOutsideDecision(%q) = %+v", reply, decision)
		}
	}
}

func TestOutsideAccessPolicyValues(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	for value, want := range map[string]string{
		`{}`:                          OutsideAccessReview,
		`{"outside_access":""}`:       OutsideAccessReview,
		`{"outside_access":"review"}`: OutsideAccessReview,
		`{"outside_access":" ASK "}`:  OutsideAccessAsk,
		`{"outside_access":"deny"}`:   OutsideAccessDeny,
		`{"outside_access":"denny"}`:  OutsideAccessDeny,
		`{"outside_access":"always"}`: OutsideAccessDeny,
		`{"outside_access":1}`:        OutsideAccessDeny,
		`not json`:                    OutsideAccessDeny,
	} {
		if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if policy := outsideAccessPolicy(); policy != want {
			t.Errorf("settings %s gave policy %q, want %q", value, policy, want)
		}
	}
}

func TestOutsideAccessPolicyReadErrorDenies(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	if err := os.Mkdir(filepath.Join(config, "settings.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if policy := outsideAccessPolicy(); policy != OutsideAccessDeny {
		t.Fatalf("policy with unreadable settings = %q", policy)
	}
}

func TestOutsideApprovalBindsExactRequest(t *testing.T) {
	ctx := context.Background()
	target := t.TempDir()
	access := &outsideAccess{policy: OutsideAccessAsk, workspace: t.TempDir()}
	options := RunOptions{JobID: "job", State: &userInputCheckpoint{}}
	request := func(id, path, level, reason string) string {
		t.Helper()
		call := outsideCall(id, requestOutsideAccessTool, map[string]string{"path": path, "access": level, "reason": reason})
		_, err := access.handle(ctx, call, options)
		var input *UserInputRequiredError
		if !errors.As(err, &input) || !input.HumanOnly || input.ToolCallID == id {
			t.Fatalf("approval = %+v, %v", input, err)
		}
		return input.ToolCallID
	}
	const reason = "read requested notes"
	pending := request("same", target, "read", reason)
	if request("same", target, "read", reason) != pending {
		t.Fatal("same pending request did not resume")
	}
	for _, changed := range []string{
		request("new", target, "read", reason), request("same", t.TempDir(), "read", reason),
		request("same", target, "write", reason), request("same", target, "read", "different purpose"),
	} {
		if pending == changed {
			t.Fatal("changed request could reuse the previous approval")
		}
	}
	ordinary := outsideCall(" "+pending, requestUserInputTool, map[string]string{"question": "Continue?"})
	if _, err := resolveUserInputTool(ctx, ordinary, options); err == nil {
		t.Fatal("ordinary prompt could supply an approval response")
	}
}

func TestOutsideGrantRevalidatedOnResumeAndCacheHit(t *testing.T) {
	config := t.TempDir()
	t.Setenv("PEARL_CONFIG_DIR", config)
	workspace, target := t.TempDir(), workspacepath.CanonicalPath(t.TempDir())
	call := outsideCall("grant", requestOutsideAccessTool, map[string]string{"path": target, "access": "write", "reason": "edit project notes"})
	access := &outsideAccess{policy: OutsideAccessReview, workspace: workspace, review: func(context.Context, string, outsideRequest) (outsideDecision, error) {
		return outsideDecision{Allow: true}, nil
	}}
	result, err := access.handle(context.Background(), call, RunOptions{})
	if err != nil || !result.Success {
		t.Fatalf("initial grant = %+v, %v", result, err)
	}
	content := mustJSON(t, result)
	changed := outsideCall(call.ID, requestOutsideAccessTool, map[string]string{"path": target, "access": "read", "reason": "read project notes"})
	if access.remember([]byte(content), &changed) {
		t.Fatal("reused a cached grant for a different request with the same tool ID")
	}
	for _, policy := range []string{OutsideAccessReview, OutsideAccessAsk, OutsideAccessDeny} {
		t.Run(policy, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(mustJSON(t, map[string]string{"outside_access": policy})), 0o600); err != nil {
				t.Fatal(err)
			}
			want := policy == OutsideAccessReview
			resumed := newOutsideAccess("", workspace, []agentMessage{toolResultMessage(call, []byte(content))}, nil)
			if (len(resumed.writableRoots()) != 0) != want {
				t.Fatalf("restored grants = %+v", resumed.grants)
			}
			cached := newOutsideAccess("", workspace, nil, nil)
			options := RunOptions{JobID: "job", State: &userInputCheckpoint{toolResult: []byte(content)}, access: cached}
			message, err := executeAgentTool(context.Background(), call, options, workspace, 4096)
			if err != nil || (len(cached.writableRoots()) != 0) != want || strings.Contains(message.Content, `"success":true`) != want {
				t.Fatalf("cache replay = %s, %+v, %v", message.Content, cached.grants, err)
			}
		})
	}
}

func TestOutsideGrantDoesNotFollowReplacedRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks can require special privileges")
	}
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	workspace := t.TempDir()
	target := filepath.Join(workspacepath.CanonicalPath(t.TempDir()), "original")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	access := newOutsideAccess("", workspace, nil, func(context.Context, string, outsideRequest) (outsideDecision, error) {
		return outsideDecision{Allow: true}, nil
	})
	call := outsideCall("grant", requestOutsideAccessTool, map[string]string{"path": target, "access": "write", "reason": "edit project notes"})
	result, err := access.handle(context.Background(), call, RunOptions{})
	if err != nil || !result.Success {
		t.Fatalf("grant = %+v, %v", result, err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), target); err != nil {
		t.Fatal(err)
	}
	resumed := newOutsideAccess("", workspace, []agentMessage{toolResultMessage(call, []byte(mustJSON(t, result)))}, nil)
	for _, current := range []*outsideAccess{access, resumed} {
		if roots := current.writableRoots(); len(roots) != 0 {
			t.Fatalf("retargeted sandbox roots = %v", roots)
		}
		browse := workspaceCall("list_files", map[string]string{"relative_path": target})
		if result := runFileTool(context.Background(), browse, workspace, 4096, current); result.Success {
			t.Fatalf("browsed a replacement root: %+v", result)
		}
	}
}

func TestOutsideAccessScreensFullProtectedPaths(t *testing.T) {
	t.Setenv("PEARL_CONFIG_DIR", t.TempDir())
	workspace, outside := t.TempDir(), workspacepath.CanonicalPath(t.TempDir())
	access := newOutsideAccess("", workspace, nil, func(context.Context, string, outsideRequest) (outsideDecision, error) {
		t.Fatal("protected path reached review")
		return outsideDecision{}, nil
	})
	for _, name := range []string{".GiT", ".claude", ".mcp.json", ".env.test"} {
		path := filepath.Join(outside, name, "nested")
		call := outsideCall("grant", requestOutsideAccessTool, map[string]string{"path": path, "access": "write", "reason": "edit project notes"})
		if result, err := access.handle(context.Background(), call, RunOptions{}); err != nil || result.Success {
			t.Fatalf("protected path grant = %+v, %v", result, err)
		}
		grant := outsideGrant{Path: path, Access: "write", Policy: OutsideAccessReview}
		grant.RequestID = grant.requestID(call)
		content := mustJSON(t, agentToolResult{Success: true, Result: grant})
		if access.remember([]byte(content), nil) {
			t.Fatalf("restored protected grant: %s", path)
		}
		access.grants = []outsideGrant{grant}
		if roots := access.writableRoots(); len(roots) != 0 {
			t.Fatalf("protected sandbox roots: %v", roots)
		}
		for _, tool := range []string{"create_directory", "list_files", "search_files", "read_file_contents"} {
			result := runFileTool(context.Background(), workspaceCall(tool, map[string]string{"relative_path": path, "query": "notes"}), workspace, 4096, access)
			if result.Success || !strings.Contains(result.Error, "not allowed") {
				t.Fatalf("%s at %s = %+v", tool, path, result)
			}
		}
	}
}

func TestApprovalMustBeAPlainYes(t *testing.T) {
	for answer, want := range map[string]bool{
		"y":                        true,
		"yes":                      true,
		" YES. ":                   true,
		"Yes!":                     true,
		"no":                       false,
		"":                         false,
		"yesterday I said no":      false,
		"yes, but not this folder": false,
		"you should not do that":   false,
		"y u want this? no":        false,
	} {
		if got := approvedByUser(answer); got != want {
			t.Errorf("approvedByUser(%q) = %v, want %v", answer, got, want)
		}
	}
}
