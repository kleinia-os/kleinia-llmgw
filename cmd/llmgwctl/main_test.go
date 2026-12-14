package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/store"
)

// llmgwctlHelperEnv turns a re-executed test binary into the CLI;
// llmgwctlArgsEnv carries the CLI arguments of that run. \x1f keeps
// arguments that contain spaces intact.
const (
	llmgwctlHelperEnv = "LLMGWCTL_WANT_HELPER"
	llmgwctlArgsEnv   = "LLMGWCTL_ARGS"
)

func TestMain(m *testing.M) {
	// Subprocess mode: runCLI re-executes this test binary to exercise the
	// real main (flag parsing, usage, os.Exit codes).
	if os.Getenv(llmgwctlHelperEnv) == "1" {
		os.Args = append([]string{"llmgwctl"},
			strings.Split(os.Getenv(llmgwctlArgsEnv), "\x1f")...)
		main()
		os.Exit(0) // main always exits
	}
	os.Exit(m.Run())
}

// runCLI runs the CLI in a fresh process and returns what it printed and
// its exit code.
func runCLI(t *testing.T, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		llmgwctlHelperEnv+"=1",
		llmgwctlArgsEnv+"="+strings.Join(args, "\x1f"))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) && err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	code := 0
	if exitErr != nil {
		code = exitErr.ExitCode()
	}
	return out.String(), errb.String(), code
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// storeFn adapts an already opened store to the lazy opener the command
// dispatch takes.
func storeFn(st *store.Store) func() *store.Store { return func() *store.Store { return st } }

// ---------------------------------------------------------------------------
// Pure validation rules
// ---------------------------------------------------------------------------

func TestCheckSourceType(t *testing.T) {
	for _, typ := range sourceTypes {
		if err := checkSourceType(typ); err != nil {
			t.Errorf("checkSourceType(%q): unexpected error %v", typ, err)
		}
	}
	for _, typ := range []string{"", "openai-chat", "OpenAI", "anthropic-messages", "openai "} {
		err := checkSourceType(typ)
		want := fmt.Sprintf("--type must be one of openai, openai-responses, anthropic (got %q)", typ)
		if err == nil || err.Error() != want {
			t.Errorf("checkSourceType(%q) = %v, want %q", typ, err, want)
		}
	}
}

func TestCheckBaseURL(t *testing.T) {
	for _, tc := range []struct {
		raw, want, wantErr string
	}{
		{raw: "http://127.0.0.1:11434/v1", want: "http://127.0.0.1:11434/v1"},
		{raw: "https://api.openai.test/v1", want: "https://api.openai.test/v1"},
		{raw: "  https://upstream.test\n", want: "https://upstream.test"},

		{raw: "", wantErr: "--base must not be empty"},
		{raw: "   ", wantErr: "--base must not be empty"},
		{raw: "127.0.0.1:9/v1", wantErr: `--base must start with http:// or https:// (got "127.0.0.1:9/v1")`},
		{raw: "ftp://upstream.test", wantErr: `--base must start with http:// or https:// (got "ftp://upstream.test")`},
		{raw: "http://", wantErr: `--base must include a host (got "http://")`},
		{raw: "https://user:secret@up.test/v1",
			wantErr: "--base must not contain a username or password; pass the credential with --key"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := checkBaseURL(tc.raw)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("checkBaseURL(%q) error = %v, want %q", tc.raw, err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("checkBaseURL(%q): unexpected error %v", tc.raw, err)
			case got != tc.want:
				t.Errorf("checkBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCheckNonNegative(t *testing.T) {
	if err := checkNonNegative("weight", 0); err != nil {
		t.Errorf("0 rejected: %v", err)
	}
	if err := checkNonNegative("weight", 7); err != nil {
		t.Errorf("7 rejected: %v", err)
	}
	err := checkNonNegative("priority", -1)
	if err == nil || err.Error() != "--priority must be 0 or greater (got -1)" {
		t.Errorf("checkNonNegative(-1) = %v", err)
	}
}

func TestParseModelFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  []string
		want    []string // "alias=upstream" spellings of the expected result
		wantErr string
	}{
		{name: "none", values: nil, wantErr: "at least one --model is required"},
		{name: "mapping", values: []string{"a=b"}, want: []string{"a=b"}},
		{name: "bare name maps to itself", values: []string{"solo"}, want: []string{"solo=solo"}},
		{name: "whitespace is trimmed", values: []string{" a = b "}, want: []string{"a=b"}},
		{name: "several", values: []string{"a=b", "c"}, want: []string{"a=b", "c=c"}},
		{name: "empty alias", values: []string{"=b"}, wantErr: `--model needs an alias before "="`},
		{name: "blank alias", values: []string{"  =b"}, wantErr: `--model needs an alias before "="`},
		{name: "empty upstream", values: []string{"a="}, wantErr: `--model "a" needs an upstream model after "="`},
		{name: "duplicate alias", values: []string{"a=b", "a=c"},
			wantErr: `--model lists the alias "a" twice`},
		{name: "duplicate after trimming", values: []string{"a=b", " a =c"},
			wantErr: `--model lists the alias "a" twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseModelFlags(tc.values)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("parseModelFlags(%v) error = %v, want %q", tc.values, err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("parseModelFlags(%v): unexpected error %v", tc.values, err)
			default:
				if len(got) != len(tc.want) {
					t.Fatalf("parseModelFlags(%v) = %v, want %v", tc.values, got, tc.want)
				}
				for i, m := range got {
					alias, up, _ := strings.Cut(tc.want[i], "=")
					if m.Alias != alias || m.UpstreamModel != up {
						t.Errorf("parseModelFlags(%v)[%d] = %+v, want %s", tc.values, i, m, tc.want[i])
					}
				}
			}
		})
	}
}

func TestCheckModelList(t *testing.T) {
	for _, tc := range []struct {
		raw, want, wantErr string
	}{
		{raw: "*", want: "*"},
		{raw: " * ", want: "*"},
		{raw: "model-a", want: "model-a"},
		{raw: " model-a , model-b ", want: "model-a,model-b"},

		{raw: "", wantErr: `--models must be "*" or a comma-separated list of aliases`},
		{raw: "   ", wantErr: `--models must be "*" or a comma-separated list of aliases`},
		{raw: "a,,b", wantErr: `--models has an empty entry (got "a,,b")`},
		{raw: ",", wantErr: `--models has an empty entry (got ",")`},
		{raw: "a,b,a", wantErr: `--models lists "a" twice`},
		{raw: "a, a", wantErr: `--models lists "a" twice`},
		{raw: "*,a", wantErr: `--models cannot combine "*" with named aliases (got "*,a")`},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := checkModelList(tc.raw)
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("checkModelList(%q) error = %v, want %q", tc.raw, err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("checkModelList(%q): unexpected error %v", tc.raw, err)
			case got != tc.want:
				t.Errorf("checkModelList(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestReadAPIKey(t *testing.T) {
	key, err := readAPIKey("sk-x", "")
	if err != nil || key != "sk-x" {
		t.Errorf("--key only: key %q err %v", key, err)
	}
	key, err = readAPIKey("", "")
	if err != nil || key != "" {
		t.Errorf("no key: key %q err %v (keyless upstreams are valid)", key, err)
	}
	if _, err := readAPIKey("sk-x", "/tmp/f"); err == nil ||
		err.Error() != "give the API key with --key or --key-file, not both" {
		t.Errorf("both flags: err %v", err)
	}
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte(" sk-file \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err = readAPIKey("", file)
	if err != nil || key != "sk-file" {
		t.Errorf("--key-file: key %q err %v", key, err)
	}
	if _, err := readAPIKey("", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing key file accepted")
	}
}

// ---------------------------------------------------------------------------
// Commands against a store
// ---------------------------------------------------------------------------

func TestSourceAddRejectsInvalidInvocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown type", []string{"src", "--type", "openaix", "--base", "http://x.test", "--model", "m"}},
		{"missing type", []string{"src", "--base", "http://x.test", "--model", "m"}},
		{"missing base", []string{"src", "--type", "openai", "--model", "m"}},
		{"base without scheme", []string{"src", "--type", "openai", "--base", "127.0.0.1:9", "--model", "m"}},
		{"base with userinfo", []string{"src", "--type", "openai", "--base", "https://u:p@x.test", "--model", "m"}},
		{"negative priority", []string{"src", "--type", "openai", "--base", "http://x.test", "--priority", "-1", "--model", "m"}},
		{"negative weight", []string{"src", "--type", "openai", "--base", "http://x.test", "--weight", "-1", "--model", "m"}},
		{"no model", []string{"src", "--type", "openai", "--base", "http://x.test"}},
		{"empty alias", []string{"src", "--type", "openai", "--base", "http://x.test", "--model", "=up"}},
		{"empty upstream", []string{"src", "--type", "openai", "--base", "http://x.test", "--model", "a="}},
		{"duplicate alias", []string{"src", "--type", "openai", "--base", "http://x.test", "--model", "a", "--model", "a"}},
		{"blank name", []string{"  ", "--type", "openai", "--base", "http://x.test", "--model", "m"}},
		{"unexpected positional", []string{"src", "extra", "--type", "openai", "--base", "http://x.test", "--model", "m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			err := sourceCmd(storeFn(st), append([]string{"add"}, tc.args...))
			if err == nil {
				t.Fatalf("sourceCmd accepted %v", tc.args)
			}
			srcs, err2 := st.ListSources()
			if err2 != nil {
				t.Fatal(err2)
			}
			if len(srcs) != 0 {
				t.Errorf("a rejected invocation was stored: %v", srcs)
			}
		})
	}
}

func TestSourceAddStoresValidSources(t *testing.T) {
	st := openTestStore(t)

	// Keyless local upstream: no --key, no --key-file.
	if err := sourceCmd(storeFn(st), []string{"add", "ollama", "--type", "openai",
		"--base", "http://127.0.0.1:11434/v1", "--model", "qwen"}); err != nil {
		t.Fatal(err)
	}
	// Key from a file, mapping, priority and weight.
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte(" sk-file \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sourceCmd(storeFn(st), []string{"add", "main", "--type", "anthropic",
		"--base", "https://api.test/v1", "--key-file", file,
		"--priority", "3", "--weight", "5",
		"--model", "claude=claude-x", "--model", "haiku"}); err != nil {
		t.Fatal(err)
	}
	srcs, err := st.ListSources()
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 2 {
		t.Fatalf("sources = %v, want 2", srcs)
	}
	byName := map[string]store.Source{}
	for _, s := range srcs {
		byName[s.Name] = s
	}
	ollama, ok := byName["ollama"]
	if !ok || ollama.APIKey != "" || ollama.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Errorf("keyless source = %+v (all: %v)", ollama, srcs)
	}
	main, ok := byName["main"]
	if !ok || main.Type != "anthropic" || main.APIKey != "sk-file" ||
		main.Priority != 3 || main.Weight != 5 || !main.Enabled {
		t.Errorf("main source = %+v", main)
	}
	maps, err := st.SourceModels(main.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(maps) != 2 || maps[0].Alias != "claude" || maps[0].UpstreamModel != "claude-x" ||
		maps[1].Alias != "haiku" || maps[1].UpstreamModel != "haiku" {
		t.Errorf("models = %v", maps)
	}
}

func TestKeyAddRejectsInvalidInvocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"empty models entry", []string{"app", "--models", "a,,b"}},
		{"duplicate model", []string{"app", "--models", "a,b,a"}},
		{"star next to aliases", []string{"app", "--models", "*,a"}},
		{"negative rpm", []string{"app", "--rpm", "-1"}},
		{"negative tpm", []string{"app", "--tpm", "-2"}},
		{"negative daily tokens", []string{"app", "--daily-tokens", "-3"}},
		{"unexpected positional", []string{"app", "extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			err := keyCmd(storeFn(st), append([]string{"add"}, tc.args...))
			if err == nil {
				t.Fatalf("keyCmd accepted %v", tc.args)
			}
			keys, err2 := st.ListKeys()
			if err2 != nil {
				t.Fatal(err2)
			}
			if len(keys) != 0 {
				t.Errorf("a rejected invocation was stored: %v", keys)
			}
		})
	}
}

func TestKeyAddStoresLimits(t *testing.T) {
	st := openTestStore(t)

	// The allow-list arrives with surrounding whitespace and is stored
	// trimmed; rpm 0 stays unlimited.
	if err := keyCmd(storeFn(st), []string{"add", "agent",
		"--models", " a , b ", "--rpm", "0", "--tpm", "10"}); err != nil {
		t.Fatal(err)
	}
	keys, err := st.ListKeys()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("keys = %v, want 1", keys)
	}
	k := keys[0]
	if k.Name != "agent" || k.Models != "a,b" || k.RPM != nil || k.TPM == nil || *k.TPM != 10 {
		t.Errorf("key = %+v", k)
	}
}

func TestUsageCommandsValidateFlags(t *testing.T) {
	st := openTestStore(t)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"limit not a number", []string{"recent", "--limit", "abc"}},
		{"limit zero", []string{"recent", "--limit", "0"}},
		{"limit negative", []string{"recent", "--limit", "-3"}},
		{"since junk", []string{"--since", "junk"}},
		{"since zero", []string{"--since", "0"}},
		{"since negative", []string{"--since", "-1h"}},
		{"recent unknown flag", []string{"recent", "--bogus"}},
		{"stray argument", []string{"recent", "now"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := usageCmd(storeFn(st), tc.args); err == nil {
				t.Errorf("usageCmd(%v) succeeded, want an error", tc.args)
			}
		})
	}

	// Valid windows run (the store is empty, so nothing is printed but the
	// table headers).
	if err := usageCmd(storeFn(st), []string{"--since", "1h"}); err != nil {
		t.Errorf("usage --since 1h: %v", err)
	}
	if err := usageCmd(storeFn(st), []string{"recent", "--limit", "5"}); err != nil {
		t.Errorf("usage recent --limit 5: %v", err)
	}
}

// ---------------------------------------------------------------------------
// The real process: usage text, exit codes
// ---------------------------------------------------------------------------

func TestHelpPrintsFullUsage(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, code := runCLI(t, args...)
			out := stdout + stderr
			if code != 0 {
				t.Errorf("exit code = %d, want 0 (output %q)", code, out)
			}
			for _, want := range append([]string{
				"source add", "source list", "source remove",
				"key add", "key list", "key suspend", "key resume", "key revoke", "key bind-aid",
				"usage recent", "[-db PATH]", "--model alias=upstream",
			}, sourceTypes...) {
				if !strings.Contains(out, want) {
					t.Errorf("help output lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestSubcommandHelp(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"source", "add", "-h"}, "--model alias=upstream"},
		{[]string{"key", "add", "-h"}, "--daily-tokens"},
		{[]string{"usage", "recent", "-h"}, "--limit"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			stdout, stderr, code := runCLI(t, tc.args...)
			out := stdout + stderr
			if code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("help output lacks %q:\n%s", tc.want, out)
			}
		})
	}
}

func TestUsageWithoutCommandExitsTwo(t *testing.T) {
	_, stderr, code := runCLI(t)
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "Usage") || !strings.Contains(stderr, "source add") {
		t.Errorf("usage text incomplete: %q", stderr)
	}
}

func TestUnknownCommandExitsTwo(t *testing.T) {
	_, stderr, code := runCLI(t, "bogus")
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, `unknown command "bogus"`) {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestSubcommandErrorExitsOne(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "state.db")
	stdout, stderr, code := runCLI(t, "--db", db, "source", "add", "bad",
		"--type", "openaix", "--base", "http://x.test", "--model", "m")
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, "error:") || !strings.Contains(stderr, "openai-responses") {
		t.Errorf("stderr = %q", stderr)
	}
	if stdout != "" {
		t.Errorf("a rejected add printed %q on stdout", stdout)
	}
	// The rejected run left no source behind (checked in another process,
	// since the subprocess closed the database).
	stdout, _, code = runCLI(t, "--db", db, "source", "list")
	if code != 0 {
		t.Fatalf("source list: exit %d, stderr %s", code, stderr)
	}
	if !strings.HasPrefix(stdout, "ID") || strings.Count(stdout, "\n") != 1 {
		t.Errorf("source list printed %q, want only the header row", stdout)
	}
}

func TestNoStrayDatabaseWithoutCommand(t *testing.T) {
	// Running without a command must not silently create the packaged
	// daemon's database either — the usage path exits before the store is
	// opened, and -db must be given for any real work.
	dir := t.TempDir()
	runCLI(t, "--db", filepath.Join(dir, "state.db"))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("files created without a command: %v", entries)
	}
}

func TestBecomeDBOwnerLeavesOtherUsersAlone(t *testing.T) {
	// Only root adopts the owner; for everyone else nothing changes, and a
	// missing database is still created by the invoking user (the local
	// development workflow: configure first, start the daemon second).
	if os.Geteuid() == 0 {
		t.Skip("the root behaviour is exercised on a system install")
	}
	path := filepath.Join(t.TempDir(), "state.db")
	if err := becomeDBOwner(path); err != nil {
		t.Fatalf("becomeDBOwner: %v", err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("the database must still be creatable: %v", err)
	}
	st.Close()
}
