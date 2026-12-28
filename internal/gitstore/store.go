// Package gitstore is the bare mirrors on the state volume and every git child
// that writes them. Java: MirrorStore and GitRunner.
//
// # On disk
//
// The Java daemon wrote the same volume, an older version of this one may read it
// again, and release containers mount a mirror's objects read-only.
//
//	<projectId>/<name>.git         a mirror, "held" once its HEAD is a file
//	<projectId>/.<name>.git.clone  an unfinished clone, or what a removal has
//	                               still to delete; deleted at start
//
// A mirror is made by "git clone --mirror" into the hidden name, repacked with a
// bitmap, and renamed into place; from then on "git fetch --prune" with
// +refs/*:refs/* makes its refs the githost's. HEAD stays what it was when the
// mirror was cloned. The url is spelled on every fetch, so a changed githost url
// needs no change on disk.
//
// # The token
//
// It reaches git in the environment alone, as a header for the githost's urls
// only: a command line can be read by others, and a mirror's config outlives it.
//
// # Who may call what
//
// Sync and Remove of one mirror must never overlap, which gitsync.Queue sees to.
// Everything else may be called at any time.
//
// # What a reader may rely on
//
// Whoever runs git on a mirror (the git part's HTTP side) needs no lock, and
// must expect this beside it:
//
//   - A fetch: refs change one by one, objects come before the ref that needs them.
//   - git's upkeep: packs below 100 MB are replaced by others with the same objects.
//   - The mirror's end. It leaves its name in one step, so it is found whole or
//     not at all, but a git that already runs in it loses its files and fails. Its
//     client must then not be told that the answer was complete.
//
// Ask Held (or gitsync.Node.Servable) for every request anew.
//
// # After a power cut
//
// git does not sync the few loose objects and refs of a small fetch, so their
// files can be there without a byte. Every fetch and clone of that mirror then
// fails. Sweep, once per start, deletes a mirror that has such a file, and it is
// cloned like any other that is not held. It goes by the empty file and never by
// what git says: that differs by version and can look like a fault of the network.
package gitstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/platform"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const partialSuffix = ".git.clone"

// bigPack is the size from which on a pack stays as it is. Workspaces hold hardlinks
// to the packs (qits-5400): one that is written anew is on the disk twice, until the
// last workspace with the old one ends.
const bigPack = "100m"

// Config is what a Store needs.
type Config struct {
	DataDir    string
	GithostURL string // settings.GithostURL: a repository is at <GithostURL>/<projectId>/<name>
	Git        *Runner
	Tokens     *token.Source
	Log        *slog.Logger
}

// Store is the mirrors below one data directory.
type Store struct {
	c      Config
	upkeep *upkeep
	// bigPack is the constant; a test takes a smaller one.
	bigPack string
	locked  sync.Map // RelativePath of each mirror whose upkeep failed on a lock file
}

// New touches nothing on disk.
func New(c Config) *Store {
	s := &Store{c: c, bigPack: bigPack}
	s.upkeep = newUpkeep(s.maintain)
	return s
}

// Stop ends git's upkeep for good. A Sync ends with its own ctx.
func (s *Store) Stop() { s.upkeep.stop() }

// Wait returns once no upkeep runs any more. Call it only after Stop.
func (s *Store) Wait() { s.upkeep.wg.Wait() }

// Path is where the mirror of repo is or would be.
func (s *Store) Path(repo platform.Repo) string {
	return filepath.Join(s.c.DataDir, repo.ProjectID, repo.Name+".git")
}

func (s *Store) partial(repo platform.Repo) string {
	return filepath.Join(s.c.DataDir, repo.ProjectID, "."+repo.Name+partialSuffix)
}

// Held says whether a finished mirror of repo is on disk.
func (s *Store) Held(repo platform.Repo) bool {
	head, err := os.Stat(filepath.Join(s.Path(repo), "HEAD"))
	return err == nil && head.Mode().IsRegular()
}

// Sync brings the mirror up to the githost: a fetch when it is held, else a
// clone. After an error the mirror is as it was. held is false when there is none
// to serve then, so that only another clone can help.
func (s *Store) Sync(ctx context.Context, repo platform.Repo) (held bool, err error) {
	if s.Held(repo) {
		damage, err := s.fetch(ctx, repo)
		if damage == "" {
			return true, err
		}
		s.warn("the mirror of %s is damaged, cloning it again: %s", repo.Label(), damage)
	}
	if err := s.clone(ctx, repo); err != nil {
		return false, err
	}
	return true, nil
}

// lockLeft is git's complaint about a lock file that is there already.
var lockLeft = regexp.MustCompile(`(\.lock'|packed-refs\.new): File exists`)

// fetch answers what git says of a mirror that is no repository, "" for one that is.
func (s *Store) fetch(ctx context.Context, repo platform.Repo) (damage string, err error) {
	if _, left := s.locked.LoadAndDelete(repo.RelativePath()); left {
		s.upkeep.end(repo)
		s.unlock(repo)
	}
	args := []string{"-C", s.Path(repo), "fetch", "--prune", "--quiet", s.upstream(repo), "+refs/*:refs/*"}
	res, err := s.network(ctx, repo, args)
	if err == nil && !res.OK() && lockLeft.MatchString(res.Output) {
		// This job is the only writer once the upkeep has ended, so the lock is of a
		// git that was killed. It would fail every fetch from now on.
		s.upkeep.end(repo)
		s.unlock(repo)
		res, err = s.network(ctx, repo, args)
	}
	if err != nil {
		return "", err
	}
	if !res.OK() {
		// Said by git here, not by the githost: what that says starts with "remote:".
		if line := res.LastLine(); strings.HasPrefix(line, "fatal: not a git repository") {
			return line, nil
		}
		return "", failed("fetch", repo, res)
	}
	s.info("fetched %s in %d ms", repo.Label(), res.millis())
	s.upkeep.ask(repo)
	return "", nil
}

// unlock deletes every lock file in the mirror. No ref's name ends in ".lock".
// Only a fetch may call it, after the upkeep's end: no other git writes then.
func (s *Store) unlock(repo platform.Repo) {
	_ = filepath.WalkDir(s.Path(repo), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		if strings.HasSuffix(path, ".lock") || entry.Name() == "packed-refs.new" {
			s.dropLock(path)
		}
		return nil
	})
}

func (s *Store) dropLock(path string) {
	s.warn("removing %s, which a killed git left behind", s.relative(path))
	if err := os.Remove(path); err != nil {
		s.warn("could not remove it: %s", err)
	}
}

// unlockUpkeep deletes the lock of a killed upkeep. git says nothing about it: it
// does nothing and exits with 0. Call it only while no upkeep runs in the mirror;
// nothing else takes this lock.
func (s *Store) unlockUpkeep(repo platform.Repo) {
	lock := filepath.Join(s.Path(repo), "objects", "maintenance.lock")
	if _, err := os.Lstat(lock); err == nil {
		s.dropLock(lock)
	}
}

func (s *Store) clone(ctx context.Context, repo platform.Repo) error {
	target, partial := s.Path(repo), s.partial(repo)
	err := os.MkdirAll(filepath.Dir(target), 0o777)
	if err == nil {
		err = os.RemoveAll(partial)
	}
	if err != nil {
		return fmt.Errorf("cannot prepare %s: %w", partial, err)
	}
	res, err := s.network(ctx, repo, []string{"clone", "--mirror", "--quiet", s.upstream(repo), partial})
	if err == nil && !res.OK() {
		err = failed("clone", repo, res)
	}
	if err != nil {
		// What cannot be deleted now is by the next attempt or the next start.
		_ = os.RemoveAll(partial)
		return err
	}
	s.repack(ctx, repo, partial)
	if ctx.Err() != nil {
		return ctx.Err() // the next start sweeps it
	}
	if err := s.place(repo, partial, target); err != nil {
		return fmt.Errorf("cannot move the clone of %s into place: %w", repo.Label(), err)
	}
	s.info("cloned %s in %d ms", repo.Label(), res.millis())
	return nil
}

// place renames the finished clone. What stands in its way is a mirror that was
// found damaged or has no HEAD: no reader can use it.
func (s *Store) place(repo platform.Repo, partial, target string) error {
	err := os.Rename(partial, target)
	if err == nil {
		return nil
	}
	if _, inTheWay := os.Lstat(target); inTheWay != nil {
		return err
	}
	s.upkeep.end(repo)
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return os.Rename(partial, target)
}

// repack gives a fresh clone the bitmap that every clone from it reads; the
// githost writes none. One thread, because a pack window per core is too much for
// a container of 512 MiB. A mirror without it serves the same bytes, only slower.
func (s *Store) repack(ctx context.Context, repo platform.Repo, mirror string) {
	res := s.c.Git.Run(ctx, []string{"-C", mirror, "-c", "pack.threads=1", "repack", "-a", "-d", "-b", "-q"}, nil)
	if !res.OK() && ctx.Err() == nil {
		s.warn("repack of %s failed after %d ms (exit %d), serving it as cloned: %s",
			repo.Label(), res.millis(), res.ExitCode, res.LastLine())
	}
}

// maintain is the upkeep git would have started by itself after a fetch, but not
// in the background, where nobody could end it. It mostly finds nothing to do.
//
// The setting comes with each run, so it holds for the mirrors that are there
// already, and their config files stay as the Java daemon knows them. The task is
// named because only gc heeds gc.bigPackThreshold: git 2.49 would take gc by itself,
// 2.54 its geometric-repack, which does not.
func (s *Store) maintain(ctx context.Context, repo platform.Repo) {
	if !s.Held(repo) {
		return
	}
	s.unlockUpkeep(repo)
	res := s.c.Git.Run(ctx, []string{"-C", s.Path(repo), "maintenance", "run", "--auto", "--quiet", "--task=gc"}, append(s.ceiling(repo),
		settings("gc.autoDetach", "false", "maintenance.autoDetach", "false", "pack.threads", "1",
			"gc.bigPackThreshold", s.bigPack)...))
	if !res.OK() && lockLeft.MatchString(res.Output) {
		// It may be the lock of a fetch that runs beside this, so it is left to the
		// next fetch, which is the only writer when it begins.
		s.locked.Store(repo.RelativePath(), true)
	}
	if !res.OK() && ctx.Err() == nil {
		s.warn("the upkeep of %s failed after %d ms (exit %d): %s", repo.Label(), res.millis(), res.ExitCode, res.LastLine())
	}
}

// network runs a git that talks to the githost, and once more with a new token
// when the githost refused the first.
func (s *Store) network(ctx context.Context, repo platform.Repo, args []string) (Result, error) {
	for again := false; ; again = true {
		bearer, err := s.c.Tokens.Token(ctx)
		if err != nil {
			return Result{}, fmt.Errorf("no token for githost: %w", err)
		}
		res := s.c.Git.Run(ctx, args, append(s.ceiling(repo), settings(
			"http."+s.c.GithostURL+"/.extraHeader", "Authorization: Bearer "+bearer,
			// See maintain.
			"maintenance.auto", "false")...))
		// A server may send back what it was sent, and git prints it.
		res.Output = strings.ReplaceAll(res.Output, bearer, logging.Redacted)
		if again || res.OK() || !refused(res) {
			return res, nil
		}
		s.c.Tokens.Drop(bearer)
	}
}

// refused is a 401, which git answers by asking for a name and a password.
func refused(res Result) bool {
	line := res.LastLine()
	return strings.HasPrefix(line, "fatal: could not read Username") || strings.HasPrefix(line, "fatal: Authentication failed")
}

// settings is git configuration, key and value in turn, as environment.
func settings(pairs ...string) []string {
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(pairs)/2)}
	for i := 0; i < len(pairs); i += 2 {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i/2, pairs[i]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i/2, pairs[i+1]))
	}
	return env
}

// ceiling keeps git from looking for a repository above a damaged mirror.
func (s *Store) ceiling(repo platform.Repo) []string {
	return []string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(s.Path(repo))}
}

func (s *Store) upstream(repo platform.Repo) string {
	return s.c.GithostURL + "/" + repo.ProjectID + "/" + repo.Name
}

func failed(what string, repo platform.Repo, res Result) error {
	return fmt.Errorf("%s of %s failed after %d ms (exit %d): %s", what, repo.Label(), res.millis(), res.ExitCode, res.LastLine())
}

// OnDisk is every directory <projectId>/<name>.git, held or not. What this store
// cannot have made is left out, so it is never removed. The repositories have no
// real id, because the disk does not know it.
func (s *Store) OnDisk() []platform.Repo {
	var found []platform.Repo
	s.walk(func(project, dir string) {
		if name, ok := strings.CutSuffix(dir, ".git"); ok {
			if repo, err := platform.NewRepo("on-disk:"+project+"/"+name, project, name); err == nil {
				found = append(found, repo)
			}
		}
	})
	return found
}

// Sweep deletes the clones and the removals that a killed process left
// unfinished, the lock of its upkeep, and each mirror that a power cut damaged:
// see emptied. Call it before the first Sync. The look into the mirrors ends with
// ctx.
func (s *Store) Sweep(ctx context.Context) {
	for _, repo := range s.OnDisk() {
		s.unlockUpkeep(repo)
		name, err := emptied(ctx, s.Path(repo))
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			s.warn("could not look at every file of the mirror of %s: %s", repo.Label(), err)
		}
		if name != "" {
			s.warn("the mirror of %s is damaged, removing it to clone it again: %s is empty", repo.Label(), name)
			s.drop(repo)
		}
	}
	s.walk(func(project, dir string) {
		name, ok := strings.CutSuffix(strings.TrimPrefix(dir, "."), partialSuffix)
		if !ok || dir[0] != '.' {
			return
		}
		repo, err := platform.NewRepo("on-disk", project, name)
		if err != nil {
			return
		}
		s.info("removing the unfinished clone %s", s.relative(s.partial(repo)))
		if err := os.RemoveAll(s.partial(repo)); err != nil {
			s.warn("could not sweep unfinished clones under %s: %s", s.c.DataDir, err)
		}
	})
}

var (
	// lookedInto are the directories of a mirror that emptied reads.
	lookedInto = regexp.MustCompile(`^(objects(/[0-9a-f]{2})?|refs(/.+)?)$`)
	// neverEmpty are the files that git never leaves empty by itself. What it was
	// writing when it was killed has another name, "tmp_obj_…" or "….lock".
	neverEmpty = regexp.MustCompile(`^(HEAD|packed-refs|objects/[0-9a-f]{2}/[0-9a-f]{38}|refs/.+)$`)
)

// emptied is the first file of the mirror that has no bytes and must have some, ""
// when there is none. It follows no links. err is the first thing that could not be
// looked at; it says nothing against the mirror.
func emptied(ctx context.Context, mirror string) (name string, err error) {
	_ = filepath.WalkDir(mirror, func(path string, entry fs.DirEntry, failed error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		if failed != nil {
			err = cmp.Or(err, failed)
			return nil
		}
		short := strings.TrimPrefix(path, mirror+"/")
		switch {
		case path == mirror:
			return nil
		case entry.IsDir():
			if !lookedInto.MatchString(short) {
				return fs.SkipDir
			}
			return nil
		// No part of a ref's name begins with a dot or ends in ".lock".
		case !entry.Type().IsRegular(), !neverEmpty.MatchString(short),
			strings.Contains(short, "/."), strings.HasSuffix(short, ".lock"):
			return nil
		}
		info, failed := entry.Info()
		if failed != nil {
			err = cmp.Or(err, failed)
			return nil
		}
		if info.Size() == 0 {
			name = short
			return fs.SkipAll
		}
		return nil
	})
	return name, err
}

// walk visits every directory in every project's directory. It follows no links.
func (s *Store) walk(visit func(project, dir string)) {
	list := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.warn("could not list the mirrors under %s: %s", dir, err)
		}
		var dirs []string
		for _, entry := range entries {
			if entry.IsDir() {
				dirs = append(dirs, entry.Name())
			}
		}
		return dirs
	}
	for _, project := range list(s.c.DataDir) {
		if platform.IsSegment(project) {
			for _, dir := range list(filepath.Join(s.c.DataDir, project)) {
				visit(project, dir)
			}
		}
	}
}

// Remove deletes the mirror of a repository that the listing no longer names,
// and its project's directory when that is empty then.
func (s *Store) Remove(repo platform.Repo) {
	mirror := s.Path(repo)
	if _, err := os.Lstat(mirror); errors.Is(err, fs.ErrNotExist) {
		return
	}
	s.upkeep.end(repo)
	if !s.drop(repo) {
		return
	}
	s.info("removed the mirror of project %s repository %s, which the listing no longer names", repo.ProjectID, repo.Name)
	// ENOTEMPTY: the project has other mirrors, or a clone under way.
	if err := syscall.Rmdir(filepath.Dir(mirror)); err != nil && err != syscall.ENOTEMPTY && err != syscall.EEXIST && err != syscall.ENOENT {
		s.warn("could not remove the empty project directory %s: %s", repo.ProjectID, err)
	}
}

// drop deletes the mirror, in which no git may run. The mirror leaves its name
// first, so a removal that is cut short leaves nothing that looks like a mirror.
func (s *Store) drop(repo platform.Repo) bool {
	mirror, away := s.Path(repo), s.partial(repo)
	_ = os.RemoveAll(away)
	if os.Rename(mirror, away) != nil {
		// A full disk may refuse the rename, and is no reason to keep the mirror.
		away = mirror
	}
	if err := os.RemoveAll(away); err != nil {
		s.warn("could not remove the mirror of %s: %s", repo.Label(), err)
		return false
	}
	return true
}

func (s *Store) relative(path string) string {
	if short, err := filepath.Rel(s.c.DataDir, path); err == nil {
		return short
	}
	return path
}

func (s *Store) info(format string, args ...any) { s.c.Log.Info(fmt.Sprintf(format, args...)) }
func (s *Store) warn(format string, args ...any) { s.c.Log.Warn(fmt.Sprintf(format, args...)) }
