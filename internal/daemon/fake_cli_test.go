package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type acpPromptAction struct {
	Print     string `json:"print,omitempty"`
	ReadReply int    `json:"read_reply,omitempty"`
}

type fakeCLISpec struct {
	Mode         string `json:"mode"`
	RecordPrefix string `json:"record_prefix,omitempty"`
	ExitCode     int    `json:"exit_code,omitempty"`
	SleepSeconds int    `json:"sleep_seconds,omitempty"`

	// claude / claude_simple
	AuthStdout  string   `json:"auth_stdout,omitempty"`
	ReadStdinTo string   `json:"read_stdin_to,omitempty"`
	StdoutLines []string `json:"stdout_lines,omitempty"`
	StderrLines []string `json:"stderr_lines,omitempty"`

	// codex / codex_app_server
	EventsFile         string              `json:"events_file,omitempty"`
	PostProxyResponses bool                `json:"post_proxy_responses,omitempty"`
	RequireArg1        string              `json:"require_arg1,omitempty"`
	MethodResponses    map[string][]string `json:"method_responses,omitempty"`

	// acp (antigravity)
	ACPAuthMethods      bool              `json:"acp_auth_methods,omitempty"`
	ACPLoginLink        string            `json:"acp_login_link,omitempty"`
	ACPSessionNewResult json.RawMessage   `json:"acp_session_new_result,omitempty"`
	ACPSessionNewStderr string            `json:"acp_session_new_stderr,omitempty"`
	ACPSessionNewSleep  int               `json:"acp_session_new_sleep,omitempty"`
	ACPPromptActions    []acpPromptAction `json:"acp_prompt_actions,omitempty"`
}

func TestMain(m *testing.M) {
	maybeRunFakeCLI()
	os.Exit(m.Run())
}

func maybeRunFakeCLI() {
	candidates := []string{os.Args[0]}
	if exe, err := os.Executable(); err == nil && exe != os.Args[0] {
		candidates = append(candidates, exe)
	}
	var specPath, binaryPath string
	for _, candidate := range candidates {
		path := candidate + ".spec.json"
		if _, err := os.Stat(path); err == nil {
			specPath = path
			binaryPath = candidate
			break
		}
	}
	if specPath == nilPath() {
		return
	}
	raw, err := os.ReadFile(specPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var spec fakeCLISpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	switch spec.Mode {
	case "claude_simple":
		runFakeClaudeSimple(spec)
	case "claude":
		runFakeClaude(spec)
	case "codex":
		runFakeCodex(spec)
	case "codex_app_server":
		runFakeCodexAppServer(spec)
	case "acp":
		runFakeACP(binaryPath, spec)
	default:
		fmt.Fprintf(os.Stderr, "unknown fake CLI mode %q\n", spec.Mode)
		os.Exit(2)
	}
	os.Exit(spec.ExitCode)
}

func nilPath() string { return "" }

func writeFakeCLIBinary(t *testing.T, directory, name string, spec fakeCLISpec) string {
	t.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	target := filepath.Join(directory, name)
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Link(executable, target); err != nil {
			src, openErr := os.Open(executable)
			if openErr != nil {
				t.Fatal(openErr)
			}
			dst, createErr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
			if createErr != nil {
				src.Close()
				t.Fatal(createErr)
			}
			_, copyErr := io.Copy(dst, src)
			src.Close()
			closeErr := dst.Close()
			if copyErr != nil {
				t.Fatal(copyErr)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}
		}
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+".spec.json", encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func appendLineFile(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func runFakeClaudeSimple(spec fakeCLISpec) {
	if spec.AuthStdout != "" && len(os.Args) > 1 && os.Args[1] == "auth" {
		fmt.Fprintln(os.Stdout, spec.AuthStdout)
		os.Exit(0)
	}
	if spec.ReadStdinTo != "" {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 64*1024), 4<<20)
		var first string
		if scanner.Scan() {
			first = scanner.Text()
		}
		if spec.ReadStdinTo != "-" {
			_ = os.WriteFile(spec.ReadStdinTo, []byte(first), 0o600)
		}
	}
	for _, line := range spec.StdoutLines {
		fmt.Fprintln(os.Stdout, line)
	}
	for _, line := range spec.StderrLines {
		fmt.Fprintln(os.Stderr, line)
	}
	if spec.SleepSeconds > 0 {
		time.Sleep(time.Duration(spec.SleepSeconds) * time.Second)
	}
}

func runFakeClaude(spec fakeCLISpec) {
	if spec.RecordPrefix != "" {
		_ = os.WriteFile(spec.RecordPrefix+".args", []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o600)
		_ = os.WriteFile(spec.RecordPrefix+".marker", []byte(os.Getenv("CLAUDECODE")), 0o600)
		if cwd, err := os.Getwd(); err == nil {
			_ = os.WriteFile(spec.RecordPrefix+".cwd", []byte(cwd+"\n"), 0o600)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	if scanner.Scan() && spec.RecordPrefix != "" {
		_ = os.WriteFile(spec.RecordPrefix+".stdin", []byte(scanner.Text()+"\n"), 0o600)
	}
	for _, line := range spec.StdoutLines {
		fmt.Fprintln(os.Stdout, line)
		if strings.Contains(line, `"control_request"`) && scanner.Scan() && spec.RecordPrefix != "" {
			appendLineFile(spec.RecordPrefix+".answers", scanner.Text())
		}
	}
}

func runFakeCodex(spec fakeCLISpec) {
	if spec.RecordPrefix != "" {
		_ = os.WriteFile(spec.RecordPrefix+".args", []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o600)
		_ = os.WriteFile(spec.RecordPrefix+".key", []byte(os.Getenv(codexAPIKeyEnvironment)), 0o600)
		if cwd, err := os.Getwd(); err == nil {
			_ = os.WriteFile(spec.RecordPrefix+".cwd", []byte(cwd+"\n"), 0o600)
		}
		stdinData, _ := io.ReadAll(os.Stdin)
		_ = os.WriteFile(spec.RecordPrefix+".stdin", stdinData, 0o600)
	} else {
		_, _ = io.Copy(io.Discard, os.Stdin)
	}

	if spec.PostProxyResponses {
		var baseURL string
		const prefix = `model_providers.openrouter.base_url="`
		for _, arg := range os.Args[1:] {
			if rest, ok := strings.CutPrefix(arg, prefix); ok && strings.HasSuffix(rest, `"`) {
				baseURL = strings.TrimSuffix(rest, `"`)
				break
			}
		}
		if baseURL == "" {
			fmt.Fprintln(os.Stderr, "missing openrouter base_url argument")
			os.Exit(3)
		}
		req, err := http.NewRequest(http.MethodPost, baseURL+"/responses", strings.NewReader(`{}`))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		req.Header.Set("Authorization", "Bearer "+os.Getenv(codexAPIKeyEnvironment))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			fmt.Fprintf(os.Stderr, "proxy returned %s\n", resp.Status)
			os.Exit(3)
		}
	}

	if spec.EventsFile != "" {
		if data, err := os.ReadFile(spec.EventsFile); err == nil {
			_, _ = os.Stdout.Write(data)
		}
	}
	for _, line := range spec.StdoutLines {
		fmt.Fprintln(os.Stdout, line)
	}
}

func runFakeCodexAppServer(spec fakeCLISpec) {
	if spec.RequireArg1 != "" && (len(os.Args) < 2 || os.Args[1] != spec.RequireArg1) {
		os.Exit(9)
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	for scanner.Scan() {
		var message struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			continue
		}
		for _, line := range spec.MethodResponses[message.Method] {
			fmt.Fprintln(os.Stdout, line)
		}
	}
}

func runFakeACP(binaryPath string, spec fakeCLISpec) {
	if spec.RecordPrefix != "" {
		_ = os.WriteFile(spec.RecordPrefix+".env", []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o600)
		if cwd, err := os.Getwd(); err == nil {
			_ = os.WriteFile(spec.RecordPrefix+".cwd", []byte(cwd+"\n"), 0o600)
		}
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if spec.RecordPrefix != "" {
			appendLineFile(spec.RecordPrefix+".requests", line)
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal([]byte(line), &message)
		id := string(message.ID)
		if id == "" {
			id = "null"
		}
		switch message.Method {
		case "initialize":
			if spec.ACPAuthMethods {
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[{"id":"oauth-personal"}]}}`+"\n", id)
			} else {
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}`+"\n", id)
			}
		case "authenticate":
			if spec.ACPLoginLink != "" {
				fmt.Fprintln(os.Stderr, spec.ACPLoginLink)
				time.Sleep(200 * time.Millisecond)
				profile := os.Getenv("GEMINI_HOME")
				if profile != "" {
					_ = os.MkdirAll(filepath.Join(profile, "antigravity-acp"), 0o700)
					_ = os.WriteFile(filepath.Join(profile, "antigravity-acp", antigravityTokenFile), []byte("{}"), 0o600)
					_ = os.WriteFile(filepath.Join(profile, "browser.txt"), []byte(fmt.Sprintf("BROWSER=[%s]\n", os.Getenv("BROWSER"))), 0o600)
				}
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		case "session/new":
			if spec.ACPSessionNewStderr != "" {
				fmt.Fprintln(os.Stderr, spec.ACPSessionNewStderr)
			}
			if spec.ACPSessionNewSleep > 0 {
				time.Sleep(time.Duration(spec.ACPSessionNewSleep) * time.Second)
			}
			result := `{"sessionId":"session-a","configOptions":[{"id":"mode","category":"mode","currentValue":"yolo"},{"id":"model","category":"model","currentValue":"gemini-default"}]}`
			if len(spec.ACPSessionNewResult) > 0 {
				result = string(spec.ACPSessionNewResult)
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, result)
		case "session/resume":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[]}}`+"\n", id)
		case "session/set_config_option":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		case "session/prompt":
			for _, action := range spec.ACPPromptActions {
				if action.Print != "" {
					fmt.Fprintln(os.Stdout, action.Print)
				}
				for i := 0; i < action.ReadReply; i++ {
					if scanner.Scan() {
						appendLineFile(binaryPath+".replies", scanner.Text())
					}
				}
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", id)
		default:
			if spec.RecordPrefix != "" {
				appendLineFile(spec.RecordPrefix+".other", line)
			}
		}
	}
}
