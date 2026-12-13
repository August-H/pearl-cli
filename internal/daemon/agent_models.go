package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/August-H/pearl-cli/agent"
)

// AgentModel is a model a signed-in CLI offers. Each CLI reports its own list, so
// Pearl doesn't have to keep one up to date.
type AgentModel struct {
	ID   string
	Name string
}

const agentModelsTimeout = 20 * time.Second

// ClaudeSignedIn reports whether the installed Claude Code CLI is signed in.
func ClaudeSignedIn(ctx context.Context) bool {
	return claudeSignIn(ctx).LoggedIn
}

// ClaudeSignInState reports whether Claude Code is installed, whether it is
// signed in, and any failure checking its status.
func ClaudeSignInState(ctx context.Context) (installed, signedIn bool, err error) {
	if _, err := FindClaude(); err != nil {
		return false, false, nil
	}
	status, err := claudeSignInStatus(ctx)
	return true, status.LoggedIn, err
}

func isClaudeAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrClaudeSignedOut) || errors.Is(err, ErrSubscriptionInvalid) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"authentication_error", "unauthorized", "not logged in", "please log in",
		"login required", "token expired", "token has expired", "invalid_grant",
		"http 401", "http 403", "status code 401", "status code 403",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

type claudeAccount struct {
	LoggedIn bool   `json:"loggedIn"`
	Email    string `json:"email"`
}

func claudeSignIn(ctx context.Context) claudeAccount {
	status, _ := claudeSignInStatus(ctx)
	return status
}

func claudeSignInStatus(ctx context.Context) (claudeAccount, error) {
	path, err := FindClaude()
	if err != nil {
		return claudeAccount{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, agentModelsTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, "auth", "status")
	command.Env = ClaudeEnvironment()
	command.WaitDelay = 2 * time.Second
	output, runErr := command.Output()
	if ctx.Err() != nil {
		return claudeAccount{}, ctx.Err()
	}
	var response struct {
		LoggedIn *bool  `json:"loggedIn"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(output, &response); err != nil || response.LoggedIn == nil {
		return claudeAccount{}, errors.New("Claude Code didn't report its sign-in status")
	}
	status := claudeAccount{LoggedIn: *response.LoggedIn, Email: response.Email}
	// The CLI exits nonzero when it successfully reports a signed-out account.
	if status.LoggedIn && runErr != nil {
		return status, runErr
	}
	return status, nil
}

// ClaudeModels asks the installed CLI which models this account can use. This is
// the CLI's startup request, so it sends no prompt and uses no tokens.
func ClaudeModels(ctx context.Context) ([]AgentModel, error) {
	response, err := claudeControlRequest(ctx, "pearl-models", "initialize")
	if err != nil {
		if isClaudeAuthError(err) {
			return nil, fmt.Errorf("%w: %s", ErrSubscriptionInvalid, err)
		}
		return nil, err
	}
	var result struct {
		Models []struct {
			Value         string `json:"value"`
			ResolvedModel string `json:"resolvedModel"`
			DisplayName   string `json:"displayName"`
			Description   string `json:"description"`
		} `json:"models"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return nil, fmt.Errorf("read Claude Code's models: %w", err)
	}
	covered := map[string]bool{}
	for _, model := range result.Models {
		value := strings.TrimSpace(model.Value)
		if value == "" || value == "default" {
			continue
		}
		covered[normalizeClaudeModelKey(value)] = true
		if resolved := normalizeClaudeModelKey(model.ResolvedModel); resolved != "" {
			covered[resolved] = true
		}
	}
	var models []AgentModel
	seen := map[string]bool{}
	for _, model := range result.Models {
		value := strings.TrimSpace(model.Value)
		if value == "" {
			continue
		}
		resolved := strings.TrimSpace(model.ResolvedModel)
		display := strings.TrimSpace(model.DisplayName)
		id := value
		var name string
		if value == "default" {
			if resolved != "" {
				if covered[normalizeClaudeModelKey(resolved)] {
					continue
				}
				id = resolved
				name = claudeModelDisplayName(resolved, resolved, "")
			} else if len(covered) > 0 {
				continue
			} else {
				name = display
			}
		} else {
			name = claudeModelDisplayName(value, resolved, display)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, AgentModel{ID: id, Name: name})
	}
	return models, nil
}

var claudeCatalogModelID = regexp.MustCompile(`^claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?(?:\[[^\]]*\])?$`)

func normalizeClaudeModelKey(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if base, _, found := strings.Cut(id, "["); found {
		id = base
	}
	return id
}

func readableClaudeModelID(id string) string {
	match := claudeCatalogModelID.FindStringSubmatch(strings.ToLower(strings.TrimSpace(id)))
	if match == nil {
		return ""
	}
	version := match[2]
	if match[3] != "" {
		version += "." + match[3]
	}
	family := match[1]
	return strings.ToUpper(family[:1]) + family[1:] + " " + version
}

func claudeModelDisplayName(value, resolved, display string) string {
	if display != "" && !strings.HasPrefix(strings.ToLower(display), "default") && strings.ContainsAny(display, "0123456789") {
		return display
	}
	if name := readableClaudeModelID(resolved); name != "" {
		return name
	}
	if name := readableClaudeModelID(value); name != "" {
		return name
	}
	return display
}

// claudeControlRequest starts the installed CLI, sends it one control request and
// returns the answer. It sends no prompt, so it uses no tokens.
func claudeControlRequest(ctx context.Context, requestID, subtype string) (json.RawMessage, error) {
	path, err := FindClaude()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, agentModelsTimeout)
	defer cancel()
	arguments := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--input-format", "stream-json", "--no-session-persistence"}
	arguments = append(arguments, claudeIsolationArguments(`{"disableAllHooks":true}`)...)
	command := exec.CommandContext(ctx, path, arguments...)
	command.Dir = os.TempDir()
	command.Env = ClaudeEnvironment()
	command.WaitDelay = 2 * time.Second
	var stderr codexTailBuffer
	command.Stderr = &stderr
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("connect to Claude Code: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("connect to Claude Code: %w", err)
	}
	stop, err := agent.StartProcessGroup(command)
	if err != nil {
		return nil, fmt.Errorf("start Claude Code: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		stop()
		_ = command.Wait()
	}()
	request, _ := json.Marshal(map[string]any{
		"type": "control_request", "request_id": requestID, "request": map[string]string{"subtype": subtype},
	})
	if _, err := stdin.Write(append(request, '\n')); err != nil {
		// A CLI that exits during startup may close stdin before we write.
		// Wait for stderr to finish copying so its error isn't lost.
		_ = stdin.Close()
		_ = command.Wait()
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return nil, fmt.Errorf("send Claude Code a request: %s: %w", detail, err)
		}
		return nil, fmt.Errorf("send Claude Code a request: %w", err)
	}
	reader := bufio.NewReaderSize(stdout, 256<<10)
	for {
		line, readErr := readProviderLine(reader)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("read Claude Code response: %w", readErr)
		}
		var message struct {
			Type     string `json:"type"`
			Response struct {
				RequestID string          `json:"request_id"`
				Subtype   string          `json:"subtype"`
				Error     string          `json:"error"`
				Response  json.RawMessage `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(line, &message) == nil && message.Type == "control_response" && message.Response.RequestID == requestID {
			if message.Response.Subtype != "success" {
				return nil, errors.New("Claude Code refused the request: " + message.Response.Error)
			}
			return message.Response.Response, nil
		}
		if readErr != nil {
			// Wait first: until then the process's stderr is still being copied.
			_ = stdin.Close()
			_ = command.Wait()
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = readErr.Error()
			}
			return nil, errors.New("Claude Code didn't answer: " + detail)
		}
	}
}

// AntigravityModels starts a session on the installed server and reads the
// choices it offers for this account. It sends no prompt.
func AntigravityModels(ctx context.Context) ([]AgentModel, error) {
	install, err := FindAntigravity()
	if err != nil {
		return nil, err
	}
	if !AntigravitySignedIn() {
		return nil, ErrAntigravitySignIn
	}
	profile, err := prepareAntigravityProfile()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, agentModelsTimeout)
	defer cancel()
	directory := filepath.Join(profile, "tmp")
	command := exec.CommandContext(ctx, install.Server, antigravityArguments(install, profile)...)
	command.Dir = directory
	command.Env = antigravityEnvironment(install, profile, false)
	var signedOut sync.Once
	signIn := make(chan struct{})
	client, stop, err := startAntigravity(command, nil, func(line string) {
		if strings.HasPrefix(line, antigravityAuthLinkPrefix) {
			signedOut.Do(func() {
				close(signIn)
				cancel()
			})
		}
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		stop()
		_ = client.wait()
	}()
	var setup acpSessionSetup
	err = client.initialize(ctx)
	if err == nil {
		err = client.call(ctx, "authenticate", map[string]any{"methodId": antigravityAuthMethod}, nil)
	}
	if err == nil {
		err = client.call(ctx, "session/new", map[string]any{"cwd": directory, "mcpServers": []any{}}, &setup)
	}
	select {
	case <-signIn:
		return nil, ErrAntigravitySignIn
	default:
	}
	if err != nil {
		if isAntigravityAuthError(err) {
			return nil, ErrAntigravitySignIn
		}
		return nil, fmt.Errorf("ask Antigravity for its models: %w", err)
	}
	for _, option := range setup.ConfigOptions {
		if option.ID == "model" {
			return flattenAntigravityModels(option.Options), nil
		}
	}
	return nil, errors.New("Antigravity didn't list its models")
}

func flattenAntigravityModels(values []acpConfigValue) []AgentModel {
	return appendAntigravityModels(nil, values, map[string]bool{})
}

func appendAntigravityModels(models []AgentModel, values []acpConfigValue, seen map[string]bool) []AgentModel {
	for _, value := range values {
		id := strings.TrimSpace(value.Value)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, AgentModel{ID: id, Name: strings.TrimSpace(value.Name)})
		}
		models = appendAntigravityModels(models, value.Options, seen)
	}
	return models
}
