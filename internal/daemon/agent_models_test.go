package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeModelHelper(t *testing.T, name string, spec fakeCLISpec) string {
	t.Helper()
	spec.Mode = "claude_simple"
	return writeFakeCLIBinary(t, t.TempDir(), name, spec)
}

func TestClaudeModelsComeFromTheCLI(t *testing.T) {
	directory := t.TempDir()
	requestFile := filepath.Join(directory, "claude.request")
	script := writeFakeCLIBinary(t, directory, "claude", fakeCLISpec{
		Mode:        "claude_simple",
		ReadStdinTo: requestFile,
		StdoutLines: []string{
			`{"type":"system","subtype":"init"}`,
			`{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","displayName":"Default"},{"value":"opus","displayName":"Opus 5.5"},{"value":"haiku","displayName":"Haiku 5.5"}]}}}`,
		},
		SleepSeconds: 30,
	})
	t.Setenv(claudePathEnvironment, script)
	models, err := ClaudeModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "opus" || models[1].Name != "Haiku 5.5" {
		t.Fatalf("models = %+v", models)
	}
	request, err := os.ReadFile(requestFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(request), `"subtype":"initialize"`) || strings.Contains(string(request), `"type":"user"`) {
		t.Fatalf("listing models must not send a prompt: %s", request)
	}
}

func TestClaudeModelsReportsFailure(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StderrLines: []string{"not logged in"},
		ExitCode:    1,
	}))
	if _, err := ClaudeModels(context.Background()); err == nil || !strings.Contains(err.Error(), "not logged in") || !errors.Is(err, ErrSubscriptionInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeModelsKeepsUnlistedDefaultAndUsesResolvedModelVersion(t *testing.T) {
	t.Run("unlisted default is kept", func(t *testing.T) {
		script := writeModelHelper(t, "claude", fakeCLISpec{
			ReadStdinTo: "-",
			StdoutLines: []string{
				`{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","resolvedModel":"claude-fable-5-2","displayName":"Default (recommended)"},{"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet"},{"value":"haiku","resolvedModel":"claude-haiku-5-5","displayName":"Haiku"}]}}}`,
			},
			SleepSeconds: 30,
		})
		t.Setenv(claudePathEnvironment, script)
		models, err := ClaudeModels(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(models) != 3 ||
			models[0] != (AgentModel{ID: "claude-fable-5-2", Name: "Fable 5.2"}) ||
			models[1] != (AgentModel{ID: "sonnet", Name: "Sonnet 5.5"}) ||
			models[2] != (AgentModel{ID: "haiku", Name: "Haiku 5.5"}) {
			t.Fatalf("models = %+v", models)
		}
	})

	t.Run("listed default is skipped and versions enrich generic names", func(t *testing.T) {
		script := writeModelHelper(t, "claude", fakeCLISpec{
			ReadStdinTo: "-",
			StdoutLines: []string{
				`{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)"},{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus"},{"value":"fable","resolvedModel":"claude-fable-5-2","displayName":"Fable"},{"value":"claude-fable-5-1[1m]","resolvedModel":"claude-fable-5-1","displayName":"Fable"},{"value":"fable","resolvedModel":"claude-fable-5-2","displayName":"Fable 5.2"}]}}}`,
			},
			SleepSeconds: 30,
		})
		t.Setenv(claudePathEnvironment, script)
		models, err := ClaudeModels(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(models) != 3 ||
			models[0] != (AgentModel{ID: "opus", Name: "Opus 5.5"}) ||
			models[1] != (AgentModel{ID: "fable", Name: "Fable 5.2"}) ||
			models[2] != (AgentModel{ID: "claude-fable-5-1[1m]", Name: "Fable 5.1"}) {
			t.Fatalf("models = %+v", models)
		}
	})
}

func TestClaudeSignInStateSeparatesErrorsFromSignedOut(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StdoutLines: []string{`{"loggedIn":true}`},
	}))
	installed, signedIn, err := ClaudeSignInState(context.Background())
	if !installed || !signedIn || err != nil {
		t.Fatalf("signed in = %v %v %v", installed, signedIn, err)
	}
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StdoutLines: []string{`{"loggedIn":false}`},
		ExitCode:    1,
	}))
	installed, signedIn, err = ClaudeSignInState(context.Background())
	if !installed || signedIn || err != nil {
		t.Fatalf("signed out = %v %v %v", installed, signedIn, err)
	}
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StdoutLines: []string{`not json`},
		ExitCode:    1,
	}))
	installed, signedIn, err = ClaudeSignInState(context.Background())
	if !installed || signedIn || err == nil {
		t.Fatalf("broken status = %v %v %v", installed, signedIn, err)
	}
}

func TestClaudeControlRequestReportsFailureWhileWriting(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StderrLines: []string{"not logged in"},
		ExitCode:    1,
	}))
	// Exceed the pipe buffer so the request cannot finish before the CLI exits.
	_, err := claudeControlRequest(context.Background(), "pearl-models", strings.Repeat("x", 1<<20))
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeSignedInReadsTheCLIStatus(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StdoutLines: []string{`{"loggedIn":true}`},
	}))
	if !ClaudeSignedIn(context.Background()) {
		t.Fatal("signed in reads as signed out")
	}
	t.Setenv(claudePathEnvironment, writeModelHelper(t, "claude", fakeCLISpec{
		StdoutLines: []string{`{"loggedIn":false}`},
	}))
	if ClaudeSignedIn(context.Background()) {
		t.Fatal("signed out reads as signed in")
	}
}

func antigravityModelServer(t *testing.T, resultJSON string, stderrLine string, sleepSeconds int) string {
	t.Helper()
	directory := t.TempDir()
	record := filepath.Join(directory, "record")
	serverName := "agy_acp_server.par"
	harnessName := "localharness_external"
	if runtime.GOOS == "windows" {
		serverName = "agy_acp_server.exe"
		harnessName = "localharness_external.exe"
	}
	server := writeFakeCLIBinary(t, directory, serverName, fakeCLISpec{
		Mode:                "acp",
		RecordPrefix:        record,
		ACPSessionNewResult: json.RawMessage(resultJSON),
		ACPSessionNewStderr: stderrLine,
		ACPSessionNewSleep:  sleepSeconds,
	})
	if err := os.WriteFile(filepath.Join(directory, harnessName), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(antigravityPathEnvironment, server)
	return record
}

func TestAntigravityModelsComeFromTheSession(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, true)
	record := antigravityModelServer(t, `{"sessionId":"s","configOptions":[{"id":"mode","category":"mode","currentValue":"default","options":[{"value":"yolo","name":"YOLO"}]},{"id":"model","category":"model","currentValue":"gemini-a","options":[{"value":"gemini-a","name":"Gemini A"},{"group":"more","name":"More","options":[{"value":"gemini-b","name":"Gemini B"}]}]}]}`, "", 0)
	models, err := AntigravityModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "gemini-a" || models[1].Name != "Gemini B" {
		t.Fatalf("models = %+v", models)
	}
	requests, err := os.ReadFile(record + ".requests")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requests), "session/prompt") {
		t.Fatal("listing models must not send a prompt")
	}
}

func TestAntigravityModelsNeedASignIn(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	antigravityModelServer(t, `{}`, "", 0)
	if _, err := AntigravityModels(context.Background()); !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("err = %v", err)
	}
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, true)
	antigravityModelServer(t, `{}`, antigravityAuthLinkPrefix+"https://accounts.google.com/x", 30)
	if _, err := AntigravityModels(context.Background()); !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("expired sign-in err = %v", err)
	}
}
