package gitstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/standin"
)

func TestTheEnvironmentIsMadeOfAFewNamesOnly(t *testing.T) {
	daemons := map[string]string{
		"PATH": "/p", "HOME": "/h", "https_proxy": "http://p:1", "NO_PROXY": "", "GIT_SSL_CAINFO": "/ca",
		"QITS_MIRROR_NODE_CLIENT_SECRET": "x", "GIT_DIR": "/x", "GIT_TRACE": "1", "LANG": "de_DE",
	}
	lookup := func(name string) (string, bool) { v, ok := daemons[name]; return v, ok }
	fixed := []string{"GIT_TERMINAL_PROMPT=0", "GIT_HTTP_LOW_SPEED_LIMIT=1000", "GIT_HTTP_LOW_SPEED_TIME=300"}
	want := append([]string{"PATH=/p", "HOME=/h", "https_proxy=http://p:1", "NO_PROXY=", "GIT_SSL_CAINFO=/ca"}, fixed...)
	if got := Environment(lookup); !slices.Equal(got, want) {
		t.Error(got)
	}
	clear(daemons)
	if got := Environment(lookup); !slices.Equal(got, append([]string{"PATH=/usr/local/bin:/usr/bin:/bin"}, fixed...)) {
		t.Error(got)
	}
}

// The values are never printed: were the child to inherit the suite's
// environment, they would be real ones.
func TestAChildGetsItsEnvironmentAndNothingOfTheDaemons(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "seen")
	git := standin.Script(t, `cat /proc/self/environ > "$SEEN"`)
	r := NewRunner(git, []string{"PATH=" + os.Getenv("PATH"), "SEEN=" + seen, "ONE=base"}, time.Minute)
	if res := r.Run(t.Context(), nil, []string{"ONE=extra", "TWO=extra"}); !res.OK() {
		t.Fatal(res)
	}
	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		name, value, _ := strings.Cut(line, "=")
		names = append(names, name)
		if (name == "ONE" || name == "TWO") && value != "extra" {
			t.Error("a call's own value does not win for " + name)
		}
	}
	slices.Sort(names)
	// PWD is the shell's own.
	if want := []string{"ONE", "PATH", "PWD", "SEEN", "TWO"}; !slices.Equal(names, want) {
		t.Error(names)
	}
}

func path() []string { return []string{"PATH=" + os.Getenv("PATH")} }

func TestAResultIsTheExitCodeAndTheEndOfTheOutput(t *testing.T) {
	git := standin.Script(t, `
case $1 in
long) i=0; while [ $i -lt 2000 ]; do echo "line $i äöü"; i=$((i+1)); done; echo "fatal: the last" >&2; echo; exit 3;;
none) exit 0;;
killed) kill -9 $$;;
esac`)
	r := NewRunner(git, path(), time.Minute)
	if res := r.Run(t.Context(), []string{"long"}, nil); res.ExitCode != 3 || res.LastLine() != "fatal: the last" ||
		len(res.Output) < 4000 || len(res.Output) > outputTail+2 || !strings.Contains(res.Output, "line 1999 äöü\n") {
		t.Error(res.ExitCode, len(res.Output), res.LastLine())
	}
	if res := r.Run(t.Context(), []string{"none"}, nil); !res.OK() || res.LastLine() != "" {
		t.Error(res)
	}
	if res := r.Run(t.Context(), []string{"killed"}, nil); res.ExitCode != 137 {
		t.Error(res)
	}
	if res := NewRunner("/nowhere/git", path(), time.Minute).Run(t.Context(), nil, nil); res.ExitCode != -1 || !strings.HasPrefix(res.LastLine(), "cannot start git: ") {
		t.Error(res)
	}
}

// pids reads the process ids a script wrote, one per line.
func pids(t *testing.T, file string, count int) []int {
	t.Helper()
	var ids []int
	standin.Await(t, "the script's processes", func() bool {
		raw, _ := os.ReadFile(file)
		ids = nil
		for _, line := range strings.Fields(string(raw)) {
			id, err := strconv.Atoi(line)
			if err != nil {
				return false
			}
			ids = append(ids, id)
		}
		return len(ids) == count
	})
	return ids
}

func wantGone(t *testing.T, ids []int) {
	t.Helper()
	for _, id := range ids {
		if err := syscall.Kill(id, 0); err != syscall.ESRCH {
			t.Errorf("process %d is still there: %v", id, err)
		}
	}
}

// asInit makes this process what the daemon is in its container: the parent of
// every orphan below it. Then a process that nobody reaps stays as a zombie.
func asInit(t *testing.T) {
	const setChildSubreaper = 36
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, setChildSubreaper, 1, 0); errno != 0 {
		t.Fatal(errno)
	}
}

// family starts a child and a grandchild that hold the output open.
const family = `
(sleep 60 & echo $! >> "$PIDS"; wait) &
echo $! >> "$PIDS"; echo $$ >> "$PIDS"
`

func TestATimeLimitEndsTheWholeGroupAndLeavesNoZombie(t *testing.T) {
	asInit(t)
	file := filepath.Join(t.TempDir(), "pids")
	r := NewRunner(standin.Script(t, family+"echo working; wait"), append(path(), "PIDS="+file), 1500*time.Millisecond)
	res := r.Run(t.Context(), nil, nil)
	if res.ExitCode != -1 || res.Output != "working\n\ngit ran past its 1 s bound" {
		t.Error(res)
	}
	wantGone(t, pids(t, file, 3))
}

func TestACancelledGitMayCleanUpAndLeavesNobody(t *testing.T) {
	asInit(t)
	file, clean := filepath.Join(t.TempDir(), "pids"), filepath.Join(t.TempDir(), "clean")
	git := standin.Script(t, `trap 'touch "$CLEAN"; exit 1' TERM`+family+"wait")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Result)
	go func() {
		done <- NewRunner(git, append(path(), "PIDS="+file, "CLEAN="+clean), time.Minute).Run(ctx, nil, nil)
	}()
	ids := pids(t, file, 3)
	cancel()
	if res := <-done; res.ExitCode != -1 || res.Took > 20*time.Second {
		t.Error(res)
	}
	if _, err := os.Stat(clean); err != nil {
		t.Error("it was killed without a warning")
	}
	wantGone(t, ids)
}

func TestAGitThatIgnoresTheSignalIsKilled(t *testing.T) {
	asInit(t)
	file := filepath.Join(t.TempDir(), "pids")
	git := standin.Script(t, `trap '' TERM`+family+"wait; sleep 60")
	r := NewRunner(git, append(path(), "PIDS="+file), 500*time.Millisecond)
	if res := r.Run(t.Context(), nil, nil); res.ExitCode != -1 || res.Took < termGrace || res.Took > 30*time.Second {
		t.Error(res)
	}
	wantGone(t, pids(t, file, 3))
}

func TestWhatAFinishedGitLeavesRunningIsEndedToo(t *testing.T) {
	asInit(t)
	file := filepath.Join(t.TempDir(), "pids")
	r := NewRunner(standin.Script(t, family+"echo done"), append(path(), "PIDS="+file), time.Minute)
	res := r.Run(t.Context(), nil, nil)
	if !res.OK() || res.Output != "done\n" || res.Took < outputWait || res.Took > 40*time.Second {
		t.Error(res)
	}
	wantGone(t, pids(t, file, 3))
}

func TestReapingOneGroupLeavesTheOthersAlone(t *testing.T) {
	asInit(t)
	r := NewRunner(standin.Script(t, "exit 4"), path(), time.Minute)
	other := exec.Command("sh", "-c", "sleep 0.3; exit 7")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if res := r.Run(t.Context(), nil, nil); res.ExitCode != 4 {
			t.Fatal(res)
		}
	}
	if err := other.Wait(); err == nil || other.ProcessState.ExitCode() != 7 {
		t.Error(err)
	}
}
