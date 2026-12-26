package proofgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The hook commands in .claude/settings.json skip Go when their input cannot
// matter to Hook. These tests run the committed commands with a stand-in `go`
// and check that they never skip an input that Hook would act on.

func hookCommand(t *testing.T, event string) string {
	t.Helper()
	b, err := os.ReadFile("../../.claude/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Hooks[event]) != 1 || len(s.Hooks[event][0].Hooks) != 1 {
		t.Fatalf("want one %s hook", event)
	}
	return s.Hooks[event][0].Hooks[0].Command
}

// runHook runs a hook command in root with a `go` that prints RAN and exits
// with goExit, and reports the command's stdout and exit code.
func runHook(t *testing.T, event, root, stdin string, goExit string) (string, int) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\ncat >/dev/null\n[ "+goExit+" = 0 ] && echo RAN\nexit "+goExit+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", hookCommand(t, event))
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "CLAUDE_PROJECT_DIR="+root)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func TestSettingsLawsHookRunsWheneverHookAsks(t *testing.T) {
	g := &Gate{Root: t.TempDir()}
	inputs := []string{
		`{"tool_input":{"file_path":"/x/LAWS.bend"}}`,
		`{"tool_input":{"file_path":"/x/LAWS.bend/"}}`,
		`{"tool_input":{"notebook_path":"LAWS.bend"}}`,
		`{"tool_input":{"file_path":"/x/\u004cAWS.bend"}}`,
		`{"tool_input":{"file_path":"/x/LAWS\u002Ebend"}}`,
		`{"tool_input":{"command":"sed -i s/a/b/ LAWS.bend"}}`,
		`{"tool_input":{"command":"echo x > LAWS.bend"}}`,
		`{"tool_input":{"command":"echo x > LAW\u0053.bend"}}`,
		`{"tool_input":{"command":"cd /x\n\ttee \"LAWS.bend\" <<'EOF'\n\\ ` + "`$(x)`" + ` %s\nEOF"}}`,
		`{"tool_input":{"command":"mv a LAWS.bend"}}`,
		`{"tool_input":{"command":"cp a LAWS.bend"}}`,
		`{"tool_input":{"command":"rm LAWS.bend"}}`,
		`{"tool_input":{"command":"python3 fix.py LAWS.bend"}}`,
		`{"tool_input":{"command":"perl -pi -e s/a/b/ LAWS.bend"}}`,
		`{"tool_input":{"command":"node -e 0 LAWS.bend"}}`,
		"{\"tool_input\":{\"command\":\"echo \xff > LAWS.bend\"}}",
	}
	for _, in := range inputs {
		var out, errb bytes.Buffer
		Hook(context.Background(), g, "laws", strings.NewReader(in), &out, &errb)
		if !strings.Contains(out.String(), `"ask"`) {
			t.Errorf("%s: Hook does not ask; bad test input", in)
		}
		if got, code := runHook(t, "PreToolUse", g.Root, in, "0"); got != "RAN\n" || code != 0 {
			t.Errorf("%s: the guard was skipped (output %q, exit %d)", in, got, code)
		}
	}
	for _, in := range []string{`{"tool_input":{"command":"go test ./..."}}`, `{"tool_input":{"file_path":"/x/PROOF.bend"}}`, ``} {
		if got, code := runHook(t, "PreToolUse", g.Root, in, "0"); got != "" || code != 0 {
			t.Errorf("%s: output %q, exit %d; want nothing", in, got, code)
		}
	}
}

// If the guard cannot build, or the checkout is gone, it must still ask.
func TestSettingsLawsHookFailsSafe(t *testing.T) {
	in := `{"tool_input":{"command":"echo x > LAWS.bend"}}`
	for _, root := range []string{t.TempDir(), "/nonexistent"} {
		got, code := runHook(t, "PreToolUse", root, in, "1")
		var out struct {
			HookSpecificOutput struct{ PermissionDecision string }
		}
		if err := json.Unmarshal([]byte(got), &out); err != nil || out.HookSpecificOutput.PermissionDecision != "ask" || code != 0 {
			t.Errorf("root %s: output %q, exit %d; want ask", root, got, code)
		}
	}
}

func TestSettingsPostHook(t *testing.T) {
	root := t.TempDir()
	for in, want := range map[string]string{
		`{"tool_input":{"file_path":"PROOF.bend"}}`:                         "RAN\n",
		`{"tool_input":{"file_path":"x.\u0062end"}}`:                        "RAN\n",
		`{"tool_input":{"file_path":"` + root + `/internal/proven/x.go"}}`:  "RAN\n",
		`{"tool_input":{"file_path":"internal//./proven/x.go"}}`:            "RAN\n",
		`{"tool_input":{"file_path":"` + root + `/internal/ats/lever.go"}}`: "",
		`{"tool_input":{"file_path":"README.md","new_string":"go test\n"}}`: "",
	} {
		if got, code := runHook(t, "PostToolUse", root, in, "0"); got != want || code != 0 {
			t.Errorf("%s: output %q, exit %d; want %q", in, got, code, want)
		}
	}
	if _, code := runHook(t, "PostToolUse", root, `{"tool_input":{"file_path":"x.bend"}}`, "3"); code != 3 {
		t.Errorf("exit %d, want the gate's own 3", code)
	}
}

func TestSettingsStopHook(t *testing.T) {
	stop := func(root string) string {
		out, _ := runHook(t, "Stop", root, "{}", "0")
		return out
	}
	git := func(root string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if got := stop(t.TempDir()); got != "RAN\n" {
		t.Errorf("no git repository: output %q, want the gate to run", got)
	}
	// Every path the gate watches, so the command's list cannot fall behind.
	for _, p := range provenPaths {
		root := t.TempDir()
		git(root, "init", "-q")
		if err := os.WriteFile(filepath.Join(root, "README.md"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := stop(root); got != "" {
			t.Errorf("unrelated change: output %q, want nothing", got)
		}
		file := filepath.Join(root, p)
		if filepath.Ext(p) == "" {
			file = filepath.Join(file, "x.go")
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := stop(root); got != "RAN\n" {
			t.Errorf("%s untracked: output %q, want the gate to run", p, got)
		}
		git(root, "add", ".")
		git(root, "commit", "-qm", "x")
		if got := stop(root); got != "" {
			t.Errorf("clean: output %q, want nothing", got)
		}
		if err := os.WriteFile(file, []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := stop(root); got != "RAN\n" {
			t.Errorf("%s modified: output %q, want the gate to run", p, got)
		}
	}
}
