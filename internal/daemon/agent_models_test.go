package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeModelScript(t *testing.T, name, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI needs a POSIX shell")
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeModelsComeFromTheCLI(t *testing.T) {
	script := writeModelScript(t, "claude", `IFS= read -r request
printf '%s' "$request" > "$0.request"
echo '{"type":"system","subtype":"init"}'
echo '{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","displayName":"Default"},{"value":"opus","displayName":"Opus 5.5"},{"value":"haiku","displayName":"Haiku 5.5"}]}}}'
sleep 30
`)
	t.Setenv(claudePathEnvironment, script)
	models, err := ClaudeModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "opus" || models[1].Name != "Haiku 5.5" {
		t.Fatalf("models = %+v", models)
	}
	request, err := os.ReadFile(script + ".request")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(request), `"subtype":"initialize"`) || strings.Contains(string(request), `"type":"user"`) {
		t.Fatalf("listing models must not send a prompt: %s", request)
	}
}

func TestClaudeModelsReportsFailure(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", "echo 'not logged in' >&2\nexit 1\n"))
	if _, err := ClaudeModels(context.Background()); err == nil || !strings.Contains(err.Error(), "not logged in") || !errors.Is(err, ErrSubscriptionInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeModelsKeepsUnlistedDefaultAndUsesResolvedModelVersion(t *testing.T) {
	t.Run("unlisted default is kept", func(t *testing.T) {
		script := writeModelScript(t, "claude", `IFS= read -r _
echo '{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","resolvedModel":"claude-fable-5-2","displayName":"Default (recommended)"},{"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet"},{"value":"haiku","resolvedModel":"claude-haiku-5-5","displayName":"Haiku"}]}}}'
sleep 30
`)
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
		script := writeModelScript(t, "claude", `IFS= read -r _
echo '{"type":"control_response","response":{"subtype":"success","request_id":"pearl-models","response":{"models":[{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)"},{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus"},{"value":"fable","resolvedModel":"claude-fable-5-2","displayName":"Fable"},{"value":"claude-fable-5-1[1m]","resolvedModel":"claude-fable-5-1","displayName":"Fable"},{"value":"fable","resolvedModel":"claude-fable-5-2","displayName":"Fable 5.2"}]}}}'
sleep 30
`)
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
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", `echo '{"loggedIn":true}'`))
	installed, signedIn, err := ClaudeSignInState(context.Background())
	if !installed || !signedIn || err != nil {
		t.Fatalf("signed in = %v %v %v", installed, signedIn, err)
	}
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", `echo '{"loggedIn":false}'; exit 1`))
	installed, signedIn, err = ClaudeSignInState(context.Background())
	if !installed || signedIn || err != nil {
		t.Fatalf("signed out = %v %v %v", installed, signedIn, err)
	}
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", `echo 'not json'; exit 1`))
	installed, signedIn, err = ClaudeSignInState(context.Background())
	if !installed || signedIn || err == nil {
		t.Fatalf("broken status = %v %v %v", installed, signedIn, err)
	}
}

func TestClaudeControlRequestReportsFailureWhileWriting(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", "echo 'not logged in' >&2\nexit 1\n"))
	// Exceed the pipe buffer so the request cannot finish before the CLI exits.
	_, err := claudeControlRequest(context.Background(), "pearl-models", strings.Repeat("x", 1<<20))
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeSignedInReadsTheCLIStatus(t *testing.T) {
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", `echo '{"loggedIn":true}'`))
	if !ClaudeSignedIn(context.Background()) {
		t.Fatal("signed in reads as signed out")
	}
	t.Setenv(claudePathEnvironment, writeModelScript(t, "claude", `echo '{"loggedIn":false}'`))
	if ClaudeSignedIn(context.Background()) {
		t.Fatal("signed out reads as signed in")
	}
}

func antigravityModelServer(t *testing.T, sessionNew string) {
	t.Helper()
	server := writeModelScript(t, "agy_acp_server.par", `while IFS= read -r line; do
  printf '%s\n' "$line" >> "$0.requests"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"authenticate"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/new"'*) `+sessionNew+` ;;
  esac
done
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(server), "localharness_external"), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(antigravityPathEnvironment, server)
}

func TestAntigravityModelsComeFromTheSession(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, true)
	antigravityModelServer(t, `printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s","configOptions":[{"id":"mode","category":"mode","currentValue":"default","options":[{"value":"yolo","name":"YOLO"}]},{"id":"model","category":"model","currentValue":"gemini-a","options":[{"value":"gemini-a","name":"Gemini A"},{"group":"more","name":"More","options":[{"value":"gemini-b","name":"Gemini B"}]}]}]}}\n' "$id"`)
	models, err := AntigravityModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "gemini-a" || models[1].Name != "Gemini B" {
		t.Fatalf("models = %+v", models)
	}
	requests, err := os.ReadFile(os.Getenv(antigravityPathEnvironment) + ".requests")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requests), "session/prompt") {
		t.Fatal("listing models must not send a prompt")
	}
}

func TestAntigravityModelsNeedASignIn(t *testing.T) {
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, false)
	antigravityModelServer(t, `printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"`)
	if _, err := AntigravityModels(context.Background()); !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("err = %v", err)
	}
	setUpAntigravity(t, `{"model":"m","max_depth":5}`, true)
	antigravityModelServer(t, `echo '`+antigravityAuthLinkPrefix+`https://accounts.google.com/x' >&2; sleep 30`)
	if _, err := AntigravityModels(context.Background()); !errors.Is(err, ErrAntigravitySignIn) {
		t.Fatalf("expired sign-in err = %v", err)
	}
}
