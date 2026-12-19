package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/August-H/pearl-cli/agent"
	"github.com/August-H/pearl-cli/internal/store"
)

type streamCheckpoints struct {
	agent.CheckpointStore
	previous []byte
	saved    []byte
	loads    int
	loadErr  error
}

func (s *streamCheckpoints) SaveToolResult(context.Context, string, string, string, string, []byte) error {
	return nil
}

func (s *streamCheckpoints) EventsOfType(context.Context, string, string) ([]store.Event, error) {
	return []store.Event{{Data: "session"}}, nil
}

func (s *streamCheckpoints) LoadTranscript(ctx context.Context, _ string) ([]byte, error) {
	s.loads++
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.previous, ctx.Err()
}

func (s *streamCheckpoints) SaveTranscript(ctx context.Context, _ string, data []byte) error {
	s.saved = data
	return ctx.Err()
}

// Exercise complete JSONL streams, including framing and transcript recording,
// without measuring subprocess or database setup.
func BenchmarkExternalStream(b *testing.B) {
	output := strings.Repeat(`line of output\n`, 1<<16)
	chunk := strings.Repeat("x", 128)
	claudeStart := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Read","input":{"file_path":"f"}}]}}` + "\n"
	for _, tc := range []struct {
		name     string
		stream   string
		claude   bool
		messages int
	}{
		{"CodexShort", `{"type":"item.completed","item":{"type":"agent_message","text":"done"}}`, false, 1},
		{"CodexReasoning", strings.Repeat(`{"type":"item.completed","item":{"type":"reasoning","text":"`+chunk+`"}}`+"\n", 512) + `{"type":"item.completed","item":{"type":"agent_message","text":"done"}}`, false, 1},
		{"CodexTool", `{"type":"item.completed","item":{"id":"t","type":"command_execution","command":"ls","exit_code":0,"aggregated_output":"` + output + `"}}`, false, 2},
		{"ClaudeShort", `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}`, true, 1},
		{"ClaudeTool", claudeStart + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":"` + output + `"}]}}`, true, 2},
		{"ClaudeBlocks", claudeStart + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"` + output + `"}]}]}}`, true, 2},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := b.Context()
			state := &streamCheckpoints{}
			b.ReportAllocs()
			for b.Loop() {
				reader := strings.NewReader(tc.stream)
				parser := &codexEventParser{ctx: ctx, state: state}
				var err error
				if tc.claude {
					session := claudeSession{parser: parser, pending: map[string]claudePendingTool{}}
					err = session.read(reader)
				} else {
					err = parser.read(reader)
				}
				if err != nil || len(parser.transcript) != tc.messages {
					b.Fatalf("messages=%d, err=%v", len(parser.transcript), err)
				}
			}
		})
	}
}

func BenchmarkExternalResume(b *testing.B) {
	config := b.TempDir()
	b.Setenv("PEARL_CONFIG_DIR", config)
	if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte("{}"), 0o600); err != nil {
		b.Fatal(err)
	}
	job := store.Job{ID: "test", WorkspaceRoot: b.TempDir(), Harness: store.HarnessClaude}
	previous, err := json.Marshal([]codexTranscriptMessage{{Role: "assistant", Content: strings.Repeat("line of output\n", 1<<17)}})
	if err != nil {
		b.Fatal(err)
	}
	state := &streamCheckpoints{previous: previous}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		run, cancel, err := startExternalRun(ctx, job, nil, state, claudeSessionEvent)
		if err != nil {
			b.Fatal(err)
		}
		run.parser.saveTranscript(run.sessionID != "")
		cancel()
		if len(state.saved) <= len(previous) {
			b.Fatal("lost transcript on resume")
		}
	}
}

func TestExternalResumeLoadsHistoryOnlyAtCheckpoint(t *testing.T) {
	writeCodexTestConfig(t, "{}")
	job := store.Job{ID: "test", WorkspaceRoot: t.TempDir(), Harness: store.HarnessClaude}
	for _, previous := range []string{
		"", "null", "[]", "[ \n ]", "[broken", "{}",
		" \n " + `[{"role":"assistant","content":"old ] answer","metadata":{"a":[42]}}]` + " \n",
	} {
		state := &streamCheckpoints{previous: []byte(previous)}
		run, cancel, err := startExternalRun(t.Context(), job, nil, state, claudeSessionEvent)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if state.loads != 0 || len(run.parser.transcript) != 1 {
			t.Fatal("resumed CLI loaded prior messages before saving")
		}
		run.parser.saveTranscript(run.sessionID != "")
		var messages []codexTranscriptMessage
		if err := json.Unmarshal(state.saved, &messages); err != nil {
			t.Fatalf("history %q: %v", previous, err)
		}
		if state.loads != 1 || len(messages) == 0 || messages[len(messages)-1].Content != codexContinuePrompt {
			t.Fatalf("missing continuation for %q: %s", previous, state.saved)
		}
		if strings.Contains(previous, "metadata") {
			if len(messages) != 2 || messages[0].Content != "old ] answer" || !strings.Contains(string(state.saved), `"metadata":{"a":[42]}`) {
				t.Fatalf("lost earlier message after cancellation: %s", state.saved)
			}
		} else if len(messages) != 1 {
			t.Fatalf("unexpected history from %q: %s", previous, state.saved)
		}
	}
}

func TestExternalResumePreservesUnreadableHistory(t *testing.T) {
	state := &streamCheckpoints{loadErr: context.DeadlineExceeded}
	parser := codexEventParser{
		state: state, transcript: []codexTranscriptMessage{{Role: "assistant", Content: "latest"}},
	}
	parser.saveTranscript(true)
	if state.loads != 1 || state.saved != nil {
		t.Fatal("replaced earlier messages after failing to read them")
	}
}

func TestCodexStreamPreservesReasoningBoundaries(t *testing.T) {
	var emitted []string
	parser := &codexEventParser{ctx: t.Context(), state: &streamCheckpoints{}, events: func(event agent.AgentEvent) error {
		emitted = append(emitted, event.Type+"="+event.Data)
		return nil
	}}
	stream := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"reasoning","text":" first "}}`,
		`{"type":"item.completed","item":{"type":"reasoning","text":"second"}}`,
		`{"type":"item.started","item":{"type":"command_execution","id":"1","command":"ls"}}`,
		`{"type":"item.completed","item":{"type":"command_execution","id":"1","command":"ls","exit_code":0}}`,
		`{"type":"item.completed","item":{"type":"reasoning","text":"third"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"answer"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"PEARL_QUESTION: **Which?**\n- A\n- B"}}`,
	}, "\n")
	if err := parser.read(strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(emitted, "|"); got != "reasoning=first|reasoning=\n\nsecond|tool=shell: ls|reasoning=third|answer=answer" {
		t.Fatalf("streamed sections = %q", got)
	}
	if len(parser.transcript) != 4 || parser.transcript[0].Reasoning != "first\n\nsecond" ||
		parser.transcript[2].Reasoning != "third" || parser.transcript[3].Reasoning != "" ||
		parser.question != "Which?\n- A\n- B" || len(parser.startedEvents) != 0 {
		t.Fatalf("unexpected parser state: %+v", parser)
	}
}

func TestClaudeStreamRetainsToolDetailsAndFullErrors(t *testing.T) {
	parser := &codexEventParser{ctx: t.Context(), job: store.Job{WorkspaceRoot: t.TempDir()}, state: &streamCheckpoints{}}
	session := claudeSession{parser: parser, pending: map[string]claudePendingTool{}}
	body := strings.Repeat("λ", codexMaxToolOutputBytes)
	stream := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"w","name":"Write","input":{"file_path":"f.go","content":"` + body + `"}},{"type":"tool_use","id":"t","name":"Other","input":{"x":42}}]}}`,
		`{"type":"user","message":{"content":"plain user prompt"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":["unsupported"]}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"w","is_error":true,"content":[{"type":"text","text":"failed:"},{"type":"image"},{"type":"text","text":"` + body + `"}]}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"still reading"}]}}`,
	}, "\n")
	if err := session.read(strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if len(session.pending) != 0 || parser.lastAnswer != "still reading" || len(parser.transcript) != 5 {
		t.Fatalf("pending=%d, answer=%s, transcript length=%d", len(session.pending), parser.lastAnswer, len(parser.transcript))
	}
	other := parser.transcript[0].ToolCalls[0].Function
	write := parser.transcript[2].ToolCalls[0].Function
	if other.Name != "Other" || other.Arguments != `{"x":42}` ||
		write.Name != "create_file" || write.Arguments != `{"relative_path":"f.go"}` {
		t.Fatalf("unexpected recorded arguments: %+v, %+v", other, write)
	}
	var result struct {
		Success bool
		Result  string
		Error   string
	}
	full := "failed:\n" + body
	if err := json.Unmarshal([]byte(parser.transcript[3].Content), &result); err != nil ||
		result.Success || result.Error != full || result.Result != codexTruncate(full) {
		t.Fatalf("error=%d bytes, result=%d bytes, err=%v", len(result.Error), len(result.Result), err)
	}
}
