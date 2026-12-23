package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/August-H/pearl-cli/internal/store"
)

func TestDashboardNewJobSaveOrRun(t *testing.T) {
	f := newDashboardJobForm("/repo", []store.Folder{{Name: "other folder", WorkspaceRoot: "/other"}})
	f.addText("  fix tests\r\nkeep the API  ")
	for range 3 {
		if result := f.handleKey('\r'); result != dashboardJobEditing {
			t.Fatalf("Enter submitted before reaching the action: %v", result)
		}
	}
	if f.handleKey('\r') != dashboardJobSave {
		t.Fatal("default must save without starting a run")
	}
	req, err := f.request(false)
	if err != nil || req.name != "" || req.prompt != "fix tests\nkeep the API" || req.workspace != "/repo" || req.folder != "" || req.run {
		t.Fatalf("wrong default request: %+v %v", req, err)
	}
	f.applyAction("previous_field")
	f.applyAction("expand")
	f.applyAction("previous")
	f.addText("  job one  ")
	f.handleKey('\t')
	f.handleKey('\t')
	f.applyAction("expand")
	if result := f.handleKey(' '); result != dashboardJobEditing {
		t.Fatal("only explicit Enter should start a run")
	}
	if result := f.handleKey('\r'); result != dashboardJobRun {
		t.Fatalf("run selection = %v", result)
	}
	frame := f.render(80, 24, false)
	for _, want := range []string{"other folder", "/other", "job one", "[ Run in background ]", "Enter run"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q in:\n%s", want, frame)
		}
	}
	req, err = f.request(true)
	if err != nil || req.name != "job one" || req.workspace != "/other" || req.folder != "other folder" || !req.run {
		t.Fatalf("wrong folder request: %+v %v", req, err)
	}
	f.applyAction("collapse")
	if f.handleKey('\r') != dashboardJobSave {
		t.Fatal("could not return to save")
	}
}

func TestDashboardNewJobValidationAndDiscard(t *testing.T) {
	f := newDashboardJobForm("/repo", nil)
	if f.handleKey(escapeKey) != dashboardJobCancelled {
		t.Fatal("empty form should cancel immediately")
	}
	f.handleKey('\t')
	f.addText("bad/name")
	f.handleKey('\t')
	if _, err := f.request(false); err == nil || f.focus != jobFieldPrompt {
		t.Fatal("missing prompt should focus the prompt")
	}
	f.addText("prompt")
	if _, err := f.request(false); err == nil || f.focus != jobFieldName || f.name.text != "bad/name" {
		t.Fatal("invalid ID should remain editable")
	}
	f.addText("one\ntwo")
	if f.name.text != "bad/name" || f.notice == "" {
		t.Fatal("multiline ID was accepted")
	}
	if f.handleKey(escapeKey) != dashboardJobEditing || !strings.Contains(f.notice, "discard") {
		t.Fatal("Esc should warn before losing a draft")
	}
	f.handleKey(21)
	f.addText("valid")
	if f.handleKey(escapeKey) != dashboardJobEditing || f.handleKey(escapeKey) != dashboardJobCancelled {
		t.Fatal("editing should reset discard confirmation")
	}
}

func TestDashboardNewJobComposer(t *testing.T) {
	f := newDashboardJobForm("/repo", nil)
	f.addText("test\\")
	f.handleKey('\r')
	f.addText("π")
	f.applyAction("previous")
	f.applyAction("end")
	f.addText("s")
	f.applyAction("draft_end")
	f.handleKey(composerNewlineKey)
	f.addText("check")
	if f.prompt.text != "tests\nπ\ncheck" || f.focus != jobFieldPrompt {
		t.Fatalf("unexpected prompt after multiline edits: %q", f.prompt.text)
	}
	f.addText(strings.Repeat("x", dashboardDraftLimit))
	if f.prompt.text != "tests\nπ\ncheck" || f.notice == "" {
		t.Fatal("oversized paste changed draft or produced no warning")
	}
}

func TestDashboardNewJobRenderFitsAndSanitizes(t *testing.T) {
	f := newDashboardJobForm("/repo", []store.Folder{{Name: "a\x1b[31m", WorkspaceRoot: "/b\n\x1b[31m"}})
	f.addText(strings.Repeat("a long prompt\x1b[31m\n", 30) + "π")
	f.handleKey('\t')
	f.addText("a long custom job ID")
	f.handleKey('\t')
	f.applyAction("expand")
	for range jobFieldCount {
		for _, size := range [][2]int{{8, 4}, {20, 8}, {24, 14}, {40, 12}, {80, 24}, {140, 60}} {
			width, height := size[0], size[1]
			frame := f.render(width, height, false)
			lines := strings.Split(frame, "\n")
			if len(lines) > height || strings.Contains(frame, "\x1b") || !utf8.ValidString(frame) {
				t.Fatalf("invalid %dx%d frame: %q", width, height, frame)
			}
			for _, line := range lines {
				if utf8.RuneCountInString(line) > width {
					t.Fatalf("row exceeds width %d: %q", width, line)
				}
			}
			if width >= 20 && f.field() != nil && !strings.Contains(frame, "█") {
				t.Fatalf("hidden cursor at %dx%d:\n%s", width, height, frame)
			}
		}
		f.handleKey('\t')
	}
}

func TestDashboardNewJobSubmit(t *testing.T) {
	for _, test := range []struct {
		name, create, wantText string
		run, failStart         bool
		wantCalls              int
		wantLevel              dashboardNoticeLevel
	}{
		{"save", `{"id":"my job","workspace_root":"/here"}`, "run my\\ job", false, false, 1, noticeSuccess},
		{"run", `{"id":"my job","workspace_root":"/here"}`, "background", true, false, 2, noticeSuccess},
		{"moved", `{"id":"my job","workspace_root":"/there"}`, "Folder changed", true, false, 1, noticeError},
		{"failed start", `{"id":"my job","workspace_root":"/here"}`, "Saved my job", true, true, 2, noticeError},
		{"failed save", "", "Duplicate", true, false, 1, noticeError},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client := &daemonClient{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected method %s", req.Method)
				}
				code, body := http.StatusOK, test.create
				switch req.URL.Path {
				case "/v1/jobs":
					var input map[string]string
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil ||
						input["prompt"] != "first\nsecond" || input["folder"] != "my folder" || input["workspace_root"] != "" {
						t.Fatalf("wrong request body: %v %v", input, err)
					}
					if body == "" {
						code, body = http.StatusConflict, `{"error":"Duplicate job ID"}`
					}
				case "/v1/jobs/my job/run":
					if calls != 2 {
						t.Fatal("started without saving")
					}
					if test.failStart {
						code, body = http.StatusConflict, `{"error":"Could not start"}`
					}
				default:
					t.Fatalf("unexpected path %q", req.URL.Path)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			request := dashboardJobRequest{prompt: "first\nsecond", folder: "my folder", workspace: "/here", run: test.run}
			id, notice := request.submit(t.Context(), client)
			if calls != test.wantCalls || (id == "") != (test.create == "") || notice.level != test.wantLevel || !strings.Contains(notice.text, test.wantText) {
				t.Fatalf("got id %q, notice %+v, %d calls", id, notice, calls)
			}
		})
	}
}
