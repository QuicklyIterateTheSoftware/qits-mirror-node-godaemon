package gitstore

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// Timeout bounds one git child. A clone of a large repository over a slow link
	// takes many minutes; what ends a stalled one is git's own low-speed limit.
	Timeout = 60 * time.Minute

	// outputTail is how many bytes of a child's output are kept, the last ones.
	outputTail = 4096
	// outputWait is how long the output may stay open after the child ended, held
	// by a child of its own.
	outputWait = 5 * time.Second
	// termGrace is what a cancelled child has to delete its lock and temporary
	// files before it is killed.
	termGrace = 2 * time.Second
	// goneWait bounds the wait for the last of a killed group.
	goneWait = 1 * time.Second
)

// inherited is what a git child may see of the daemon's environment beside PATH:
// where it lives, and how the platform is reached through a proxy or with a
// private authority. Never a credential: the daemon's client secret is there too.
var inherited = []string{
	"HOME",
	"http_proxy", "https_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO",
}

// Environment is the whole environment every git child starts from, made of
// lookup (os.LookupEnv). A 401 is a failure and never a prompt, and a transfer
// below 1000 B/s for 300 s is given up; the githost takes about a minute before
// the first byte of a large pack.
func Environment(lookup func(string) (string, bool)) []string {
	path, ok := lookup("PATH")
	if !ok {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{"PATH=" + path}
	for _, name := range inherited {
		if value, ok := lookup(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_HTTP_LOW_SPEED_LIMIT=1000", "GIT_HTTP_LOW_SPEED_TIME=300")
}

// Runner runs git.
type Runner struct {
	git     string
	env     []string
	timeout time.Duration
}

// NewRunner takes the program, Environment's result and Timeout.
func NewRunner(git string, env []string, timeout time.Duration) *Runner {
	return &Runner{git, slices.Clone(env), timeout}
}

// Binary is the git program.
func (r *Runner) Binary() string { return r.git }

// Environment is a copy of what every child starts from.
func (r *Runner) Environment() []string { return slices.Clone(r.env) }

// Result is what one git child came to.
type Result struct {
	// ExitCode is 128 and the signal for a child that a signal ended, and -1 for one
	// that ran too long, was cancelled or did not start.
	ExitCode int
	Output   string // the last 4 KiB of stdout and stderr together
	Took     time.Duration
}

// OK is exit code 0.
func (r Result) OK() bool { return r.ExitCode == 0 }

// LastLine is the output's last line, which says why git failed.
func (r Result) LastLine() string {
	text := strings.TrimSpace(r.Output)
	return text[strings.LastIndexByte(text, '\n')+1:]
}

func (r Result) millis() int64 { return r.Took.Milliseconds() }

// Run runs git with args, and extra on top of the environment, until it ends,
// ctx does, or the timeout is over. No process of it is left when it returns.
func (r *Runner) Run(ctx context.Context, args, extra []string) Result {
	started := time.Now()
	limited, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	cmd := exec.CommandContext(limited, r.git, args...)
	cmd.Env = append(r.Environment(), extra...)
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	ended := Whole(cmd)
	if err := cmd.Start(); err != nil {
		return Result{-1, "cannot start git: " + err.Error(), time.Since(started)}
	}
	// Its error tells nothing that the state does not. The output that was still
	// open after outputWait is one, for a git that did what it was asked to.
	_ = cmd.Wait()
	ended()
	code, text := exitCode(cmd), out.text()
	if code != 0 && limited.Err() != nil {
		code = -1
		if ctx.Err() == nil {
			text += "\ngit ran past its " + strconv.FormatInt(int64(r.timeout.Seconds()), 10) + " s bound"
		}
	}
	return Result{code, text, time.Since(started)}
}

func exitCode(cmd *exec.Cmd) int {
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

// Whole makes cmd, which exec.CommandContext made and which was not started yet,
// a process group that ends as a whole. git does its work in children, and the
// daemon is process 1 of its container: nobody else ends or reaps what is left.
//
// When the command's ctx ends, the group gets a SIGTERM, on which git deletes its
// lock files, and a SIGKILL after termGrace. Call ended after cmd.Wait: it ends
// and reaps what is still there of the group.
func Whole(cmd *exec.Cmd) (ended func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = outputWait
	var hard *time.Timer // written before Wait returns, read after it
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		err := syscall.Kill(-pid, syscall.SIGTERM)
		hard = time.AfterFunc(termGrace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		return err
	}
	return func() {
		if hard != nil {
			hard.Stop()
		}
		if cmd.Process != nil {
			endGroup(cmd.Process.Pid)
		}
	}
}

// endGroup kills what is left of a group whose leader was waited for.
func endGroup(group int) {
	deadline := time.Now().Add(goneWait)
	for !errors.Is(syscall.Kill(-group, syscall.SIGKILL), syscall.ESRCH) && time.Now().Before(deadline) {
		// Orphans of the group became children of process 1. Waiting for this group
		// alone takes no other child's end away from its own Wait.
		for {
			if pid, err := syscall.Wait4(-group, nil, syscall.WNOHANG, nil); pid <= 0 || err != nil {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// tail keeps the end of what is written to it.
type tail struct {
	mu   sync.Mutex // an output that stays open is still copied after Wait
	kept []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.kept = append(t.kept, p...)
	if over := len(t.kept) - outputTail; over > 0 {
		t.kept = append(t.kept[:0], t.kept[over:]...)
	}
	return len(p), nil
}

func (t *tail) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.kept), "�")
}
