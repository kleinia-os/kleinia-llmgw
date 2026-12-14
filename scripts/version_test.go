package scripts

// These tests run version.sh against throwaway git repositories. The package
// version is derived from git at build time, and every shape the working tree
// can have — on a tag, after a tag, without any tag, with uncommitted changes —
// must yield the coordinates rpm orders by: version first, release second.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// git runs git in dir with the test's own identity and no user configuration,
// so a global commit signing or template setting cannot interfere.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// script is version.sh by absolute path: the tests run it in repositories
// other than the package directory.
var script = func() string {
	path, err := filepath.Abs("version.sh")
	if err != nil {
		panic(err)
	}
	return path
}()

// version runs the script in dir and returns its output and exit status.
func version(dir, mode string) (string, int) {
	cmd := exec.Command("bash", script, mode)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return strings.TrimSpace(string(out)), ee.ExitCode()
	}
	return strings.TrimSpace(string(out)), -1
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	commit(t, dir, "a")
	return dir
}

func commit(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-qm", "add "+name)
}

func check(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for _, mode := range []string{"version", "release", "tag"} {
		if got, code := version(dir, mode); code != 0 || got != want[mode] {
			t.Errorf("%s = %q (exit %d), want %q", mode, got, code, want[mode])
		}
	}
}

func TestVersionOnTag(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "v0.2.0")
	check(t, dir, map[string]string{"version": "0.2.0", "release": "1", "tag": "0.2.0"})
}

func TestVersionAfterTag(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "v0.2.0")
	for _, name := range []string{"b", "c", "d"} {
		commit(t, dir, name)
	}
	hash := git(t, dir, "rev-parse", "--short", "HEAD")
	check(t, dir, map[string]string{
		"version": "0.2.0", "release": "3.g" + hash, "tag": "0.2.0-3.g" + hash,
	})
}

func TestVersionWithoutTag(t *testing.T) {
	dir := newRepo(t)
	hash := git(t, dir, "rev-parse", "--short", "HEAD")
	check(t, dir, map[string]string{
		"version": "0.0.0", "release": "g" + hash, "tag": "0.0.0-g" + hash,
	})
}

func TestTagsThatAreNotVersionsAreIgnored(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "checkpoint")
	commit(t, dir, "b")
	hash := git(t, dir, "rev-parse", "--short", "HEAD")
	check(t, dir, map[string]string{"version": "0.0.0", "release": "g" + hash, "tag": "0.0.0-g" + hash})
}

func TestPreReleaseTagKeepsItsSuffixBeforeTheRelease(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "v1.2.3-rc.1")
	check(t, dir, map[string]string{"version": "1.2.3~rc.1", "release": "1", "tag": "1.2.3-rc.1"})
}

func TestUncommittedChangesMarkTheReleaseDirty(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "v0.2.0")
	commit(t, dir, "b")
	if err := os.WriteFile(filepath.Join(dir, "b"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	hash := git(t, dir, "rev-parse", "--short", "HEAD")
	check(t, dir, map[string]string{
		"version": "0.2.0", "release": "1.g" + hash + ".dirty", "tag": "0.2.0-1.g" + hash + ".dirty",
	})
}

func TestUntrackedFilesLeaveTheReleaseClean(t *testing.T) {
	dir := newRepo(t)
	git(t, dir, "tag", "v0.2.0")
	if err := os.WriteFile(filepath.Join(dir, "untracked"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	check(t, dir, map[string]string{"version": "0.2.0", "release": "1", "tag": "0.2.0"})
}

func TestOutsideAGitCheckoutItFails(t *testing.T) {
	if got, code := version(t.TempDir(), "version"); code != 1 {
		t.Errorf("outside a git checkout: %q (exit %d), want exit 1", got, code)
	}
}

func TestUnknownArgumentIsRejected(t *testing.T) {
	if _, code := version(newRepo(t), "build"); code != 2 {
		t.Errorf("unknown argument: exit %d, want 2", code)
	}
}
