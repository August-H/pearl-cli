package verification

import (
	"slices"
	"testing"
)

func TestRecognizesExecutedTestCommands(t *testing.T) {
	for _, test := range []struct {
		command string
		want    bool
	}{
		{"PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v", true},
		{"cd app && go test ./...", true},
		{"npm run test -- --run", true},
		{"python3.12 -m pytest", true},
		{"/usr/bin/python3.12 -m pytest", false},
		{"pytest", true},
		{"echo pytest", false},
		{"pytest-fake", false},
		{"python3 -c 'print(\"pytest\")'", false},
		{"cat <<'EOF'\npython3 -m unittest\nEOF", false},
		{"apply_patch <<'PATCH'\n+go test ./...\nPATCH\npython3 -m unittest -v", false},
		{"pytest || true", false},
		{"pytest; echo done", false},
		{"pytest | tee results", false},
		{"echo 'example; pytest'", false},
		{"cd 'sub dir' && python3 -m unittest -v", true},
		{"cd '/tmp/test app' && python3 -m unittest -v", false},
		{"python3 -m unittest && go test ./...", true},
	} {
		if got := Shell(test.command); got != test.want {
			t.Errorf("Shell(%q)=%v, want %v", test.command, got, test.want)
		}
	}
}

func TestParseCommand(t *testing.T) {
	prog, args, ok := ParseCommand(`go test -run "Test Foo" ./...`)
	if !ok || prog != "go" || len(args) != 4 || args[2] != "Test Foo" {
		t.Fatalf("ParseCommand = %q, %v, %v", prog, args, ok)
	}
	for _, rejected := range []string{
		"cd app && go test ./...",
		"FOO=1 go test ./...",
		"pytest; echo done",
		"echo pytest",
		"/tmp/pytest",
		"./pytest",
		"go test -exec /bin/sh ./...",
		"go test -list . ./...",
		"pytest --collect-only",
		"",
	} {
		if _, _, ok := ParseCommand(rejected); ok {
			t.Errorf("ParseCommand(%q) unexpectedly succeeded", rejected)
		}
	}
}

func TestCommandHardening(t *testing.T) {
	allowed := []struct {
		program string
		args    []string
	}{
		{"go", []string{"test", "-v", "-run", "TestFoo", "-count=1", "-cover", "-failfast", "-race", "./..."}},
		{"go", []string{"test", "-coverprofile=coverage.out", "./internal/store/..."}},
		{"pytest", []string{"-v", "-vv", "-k", "foo or bar", "tests/foo.py"}},
		{"pytest", []string{"tests/test_a.py::TestCls::test_fn"}},
		{"pytest.exe", []string{"-v"}},
		{"python3", []string{"-m", "unittest", "-v"}},
		{"python3.12", []string{"-m", "pytest", "tests/foo.py"}},
		{"cargo", []string{"test", "--workspace"}},
		{"npm", []string{"run", "test", "--", "--run"}},
		{"make", []string{"test"}},
		{"dotnet", []string{"test", "--verbosity", "normal"}},
	}
	for _, tc := range allowed {
		if !Command(tc.program, tc.args) {
			t.Errorf("Command(%q, %v) = false, want true", tc.program, tc.args)
		}
	}

	rejected := []struct {
		program string
		args    []string
	}{
		// Executable path traversal / absolute paths
		{"/tmp/pytest", nil},
		{"./pytest", nil},
		{"../pytest", nil},
		{`.\pytest.exe`, nil},
		{"/usr/bin/go", []string{"test", "./..."}},
		{"C:pytest.exe", nil},
		{"", nil},
		{".", nil},
		{"..", nil},

		// Dangerous execution / escape flags
		{"go", []string{"test", "-exec", "/bin/sh", "./..."}},
		{"go", []string{"test", "--exec=/bin/sh", "./..."}},
		{"go", []string{"test", "-toolexec", "/tmp/evil", "./..."}},
		{"go", []string{"test", "--toolexec=/tmp/evil", "./..."}},
		{"go", []string{"test", "-C", "other", "./..."}},
		{"make", []string{"test", "-C/tmp"}},
		{"make", []string{"test", "-f", "evil.mk"}},
		{"make", []string{"test", "-f/tmp/evil.mk"}},
		{"make", []string{"test", "--file=evil.mk"}},
		{"make", []string{"test", "--makefile", "evil.mk"}},
		{"cargo", []string{"test", "--manifest-path", "other/Cargo.toml"}},
		{"cargo", []string{"test", "--manifest-path=other/Cargo.toml"}},
		{"npm", []string{"test", "--prefix", "other"}},
		{"pytest", []string{"--config", "evil.ini"}},
		{"pytest", []string{"-c", "evil.ini"}},
		{"pytest", []string{"-c/tmp/evil.ini"}},
		{"go", []string{"test", "-c", "./..."}},
		{"npm", []string{"test", "--", "--eval", "process.exit(0)"}},
		{"npm", []string{"test", "--", "-e", "process.exit(0)"}},
		{"make", []string{"test", "SHELL=/bin/sh"}},
		{"make", []string{"test", "MAKE=evil"}},
		{"make", []string{"test", "CC=evil"}},
		{"make", []string{"test", "CXX=evil"}},

		// Non-executing / dry-run flags
		{"pytest", []string{"-h"}},
		{"go", []string{"test", "-help"}},
		{"pytest", []string{"--help"}},
		{"pytest", []string{"-V"}},
		{"go", []string{"test", "-version"}},
		{"pytest", []string{"--version"}},
		{"pytest", []string{"--collect-only"}},
		{"pytest", []string{"--co"}},
		{"cargo", []string{"test", "--no-run"}},
		{"go", []string{"test", "-list", "."}},
		{"go", []string{"test", "-list=."}},
		{"cargo", []string{"test", "--", "--list"}},
		{"go", []string{"test", "-n", "./..."}},
		{"make", []string{"test", "-n"}},
		{"make", []string{"test", "--dry-run"}},
		{"make", []string{"test", "--just-print"}},
		{"make", []string{"test", "-q"}},
		{"make", []string{"test", "--question"}},

		// Path traversal & absolute path arguments
		{"pytest", []string{"../outside/test_evil.py"}},
		{"pytest", []string{"tests/../../outside.py"}},
		{"pytest", []string{".."}},
		{"pytest", []string{`..\outside.py`}},
		{"pytest", []string{"/tmp/test_evil.py"}},
		{"pytest", []string{"~/test_evil.py"}},
		{"pytest", []string{"~"}},
		{"pytest", []string{`C:\evil\test.py`}},
		{"pytest", []string{`\Windows\test.py`}},
		{"go", []string{"test", "-coverprofile=/tmp/out", "./..."}},
		{"go", []string{"test", "-coverprofile=../out", "./..."}},
	}
	for _, tc := range rejected {
		if Command(tc.program, tc.args) {
			t.Errorf("Command(%q, %v) = true, want false", tc.program, tc.args)
		}
	}
}

func TestShellHardeningEnvAndCd(t *testing.T) {
	allowed := []string{
		"PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v",
		"CI=true npm test",
		"env CI=1 go test ./...",
		"cd app && go test ./...",
		"cd ./sub/dir && pytest tests/foo.py",
		"cd 'sub dir' && python3 -m pytest",
	}
	for _, cmd := range allowed {
		if !Shell(cmd) {
			t.Errorf("Shell(%q) = false, want true", cmd)
		}
	}

	rejected := []string{
		// Dangerous environment variables
		"PATH=/tmp/evil pytest",
		"env PATH=/tmp/evil go test ./...",
		"path=/tmp/evil pytest",
		"LD_PRELOAD=/tmp/evil.so pytest",
		"LD_LIBRARY_PATH=/tmp/evil go test ./...",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib pytest",
		"PYTHONPATH=/tmp/evil python3 -m pytest",
		"PYTHONSTARTUP=/tmp/evil.py python3 -m unittest",
		"NODE_OPTIONS=--require=/tmp/evil.js npm test",
		"RUBYOPT=-r/tmp/evil pytest",
		"PERL5OPT=-Mevil pytest",
		"BASH_ENV=/tmp/evil.sh make test",
		"ENV=/tmp/evil.sh make test",
		"IFS=: go test ./...",
		"GIT_SSH_COMMAND=evil go test ./...",
		"SHELL=/bin/sh make test",
		"GOCACHE=/tmp/evil go test ./...",
		"GOMODCACHE=/tmp/evil go test ./...",
		"CGO_CFLAGS=-evil go test ./...",
		"CC=/tmp/evil go test ./...",
		"CXX=/tmp/evil go test ./...",
		"MAKEFLAGS=-e make test",

		// Unsafe cd targets
		"cd /tmp && pytest",
		"cd '/tmp/test app' && go test ./...",
		"cd .. && go test ./...",
		"cd a/../.. && go test ./...",
		`cd 'a\..\..' && pytest`,
		"cd ~ && pytest",
		"cd ~/app && pytest",
		"cd '$HOME' && pytest",
		`cd 'C:\app' && pytest`,
		"cd C:/app && pytest",
		`cd '\share' && pytest`,
		`cd '\\server\share' && pytest`,
		"cd - && pytest",
	}
	for _, cmd := range rejected {
		if Shell(cmd) {
			t.Errorf("Shell(%q) = true, want false", cmd)
		}
	}
}

func TestAffectsTests(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"", false},
		{"README.md", false},
		{"docs/guide.RST", false},
		{"notes.txt", false},
		{"docs/changelog.TXT", false},
		{"CMakeLists.txt", true},
		{"sub/CMakeLists.txt", true},
		{`sub\CMakeLists.txt`, true},
		{"cmakelists.txt", true},
		{"requirements.txt", true},
		{"requirements-dev.txt", true},
		{"deps/REQUIREMENTS_TEST.TXT", true},
		{"constraints.txt", true},
		{"constraints-py312.txt", true},
		{"deps/CONSTRAINTS.TXT", true},
		{"main.go", true},
		{"Makefile", true},
	} {
		if got := AffectsTests(tc.path); got != tc.want {
			t.Errorf("AffectsTests(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestFormatCommandRoundTrip(t *testing.T) {
	cases := []struct {
		program string
		args    []string
	}{
		{"go", []string{"test", "-v", "./..."}},
		{"go", []string{"test", "-run", "Test Foo", "./..."}},
		{"go", []string{"test", "-run", `Test's "Foo" $1`, "./..."}},
		// Argument injection attempt must stay a single argument, not split into -exec.
		{"go", []string{"test", "-run", "TestFoo -exec /bin/sh", "./..."}},
		{"go", []string{"test", "-run", "", "./..."}},
		{"pytest", []string{"-k", "a and not b; echo pwned", "tests/foo.py"}},
	}
	for _, tc := range cases {
		formatted := FormatCommand(tc.program, tc.args)
		gotProg, gotArgs, ok := ParseCommand(formatted)
		if !ok {
			t.Fatalf("ParseCommand(FormatCommand(%q, %v)) = %q -> ok=false", tc.program, tc.args, formatted)
		}
		if gotProg != tc.program || !slices.Equal(gotArgs, tc.args) {
			t.Fatalf("round-trip mismatch for %q:\n got:  %q %#v\n want: %q %#v", formatted, gotProg, gotArgs, tc.program, tc.args)
		}
	}
	if got := FormatCommand("go", []string{"test", "-v", "./..."}); got != "go test -v ./..." {
		t.Fatalf("FormatCommand simple = %q, want %q", got, "go test -v ./...")
	}
	if got := FormatCommand("", nil); got != "" {
		t.Fatalf("FormatCommand empty = %q, want empty", got)
	}
}
