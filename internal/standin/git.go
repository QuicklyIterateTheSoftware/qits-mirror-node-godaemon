// Package standin is what the tests dial instead of the platform, and their own
// git. Java: StandInPlatform and Gits. Nothing but tests may import it.
package standin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// GitEnv is an environment that no git configuration of this machine reaches.
func GitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=suite", "GIT_AUTHOR_EMAIL=suite@example.invalid",
		"GIT_COMMITTER_NAME=suite", "GIT_COMMITTER_EMAIL=suite@example.invalid",
	}
}

// Git runs git in dir and answers its output without the last newline.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := TryGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// TryGit is Git for a command that may fail.
func TryGit(t testing.TB, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = GitEnv(t.TempDir())
	out, err := cmd.CombinedOutput()
	return strings.TrimSuffix(string(out), "\n"), err
}

// Bare makes an empty bare repository with the default branch main.
func Bare(t testing.TB, dir string) string {
	t.Helper()
	Git(t, "", "init", "--quiet", "--bare", "--initial-branch=main", dir)
	return dir
}

// Commit puts a new commit onto ref of the bare repository, or makes ref with it,
// and answers its id. Its one file holds message.
func Commit(t testing.TB, bare, ref, message string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "README.md")
	if err := os.WriteFile(file, []byte(message+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	blob := Git(t, bare, "hash-object", "-w", file)
	mktree := exec.CommandContext(t.Context(), "git", "mktree")
	mktree.Dir, mktree.Env = bare, GitEnv(t.TempDir())
	mktree.Stdin = strings.NewReader("100644 blob " + blob + "\tREADME.md\n")
	tree, err := mktree.Output()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"commit-tree", "-m", message}
	if parent, err := TryGit(t, bare, "rev-parse", "--verify", "--quiet", ref); err == nil {
		args = append(args, "-p", parent)
	}
	commit := Git(t, bare, append(args, strings.TrimSpace(string(tree)))...)
	Git(t, bare, "update-ref", ref, commit)
	return commit
}

// Script writes a program that stands in for git.
func Script(t testing.TB, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	// A child that another goroutine forks while the file is open for writing would
	// keep it open, and then it cannot be started ("text file busy").
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
