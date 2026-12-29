package artifactstore

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// HeldFile is one cached file of a part, by the path it is stored under and its
// size in bytes.
type HeldFile struct {
	Path string
	Size int64
}

// Held is every cached file of a part, by the path it is stored under, with its
// size in bytes. Hidden files are none. A file that vanishes between listing
// and stat is skipped. An error means that the list may miss some.
func (s *Store) Held(ctx context.Context, part Part) ([]HeldFile, error) {
	base := filepath.Join(s.root, string(part))
	if info, err := os.Stat(base); err != nil || !info.IsDir() {
		return nil, nil
	}
	return heldWalk(ctx, base, filepath.WalkDir)
}

func heldWalk(ctx context.Context, base string, walk func(string, fs.WalkDirFunc) error) ([]HeldFile, error) {
	var files []HeldFile
	err := walk(base, func(name string, entry fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		switch {
		case entry.Type().IsRegular():
			info, err := entry.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			files = append(files, HeldFile{Path: name[len(base):], Size: info.Size()})
		case entry.Type()&fs.ModeSymlink != 0:
			info, err := os.Stat(name)
			if err == nil && info.Mode().IsRegular() {
				files = append(files, HeldFile{Path: name[len(base):], Size: info.Size()})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// MirrorOverCap is whether mirror/ is, by what is known without a walk, over its
// cap, so that a TrimMirror is due. False before the first one.
func (s *Store) MirrorOverCap() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mirrorBytes > s.mirrorCap
}

// Trim is what one TrimMirror found and did. The first two are bytes.
type Trim struct {
	HeldBefore, HeldAfter int64
	Evicted               int
	EvictedBytes          int64
	Busy                  int
}

// TrimMirror deletes the least recently read files of mirror/ until it holds 90 %
// of its cap, when it holds more than the cap. A file that is in use, or was read
// or replaced since the walk, stays. One at a time: the caller sees to that.
func (s *Store) TrimMirror(ctx context.Context) (Trim, error) {
	type found struct {
		name         string
		size, millis int64
	}
	base := filepath.Join(s.root, string(Mirror))
	var files []found
	var before int64
	err := filepath.WalkDir(base, func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !entry.Type().IsRegular() || unfinished(entry.Name()) {
			return nil // what cannot be read counts as not held
		}
		if info, err := entry.Info(); err == nil {
			files = append(files, found{name, info.Size(), info.ModTime().UnixMilli()})
			before += info.Size()
		}
		return nil
	})
	if err != nil {
		return Trim{}, err
	}
	s.mu.Lock()
	s.mirrorBytes = before
	s.mu.Unlock()
	trim := Trim{HeldBefore: before, HeldAfter: before}
	if before <= s.mirrorCap {
		return trim, nil
	}
	target := int64(float64(s.mirrorCap) * 0.9)
	slices.SortStableFunc(files, func(a, b found) int { return cmp.Compare(a.millis, b.millis) })
	for _, f := range files {
		if trim.HeldAfter <= target {
			break
		}
		if err := ctx.Err(); err != nil {
			return trim, err
		}
		switch s.evict(f.name, filepath.Join(s.root, types, string(Mirror))+f.name[len(base):], f.millis, f.size) {
		case Busy:
			trim.Busy++
		case Deleted:
			trim.HeldAfter -= f.size
			trim.Evicted++
			trim.EvictedBytes += f.size
		}
	}
	return trim, nil
}

// evict answers Deleted, Busy, or Young for a file that stays for another
// reason. A file that vanished meanwhile counts as deleted.
func (s *Store) evict(name, typeFile string, millis, size int64) Removal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[name] > 0 {
		return Busy
	}
	info, err := os.Stat(name)
	if err == nil && info.ModTime().UnixMilli() != millis {
		return Young
	}
	if err == nil {
		err = os.Remove(name)
	}
	if err == nil {
		err = removeIfThere(typeFile)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Young
	}
	s.mirrorBytes -= size
	return Deleted
}

// unfinished is Java's own, looser idea of a temporary name. Sweep has a strict one.
func unfinished(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, tempInfix)
}

var (
	leftOver = regexp.MustCompile(`(?s)^\..+\.qits-tmp-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	oldProbe = regexp.MustCompile(`^\.ready-[0-9]+\.probe$`)
)

// Swept is what a Sweep deleted.
type Swept struct {
	Files int
	Bytes int64
}

// Sweep deletes the temporary files that a process before this one left behind,
// by the exact form of their names. This process's own are safe, so it may run
// while files are served and stored; another process on the same volume would
// lose its downloads. It goes on past what it cannot read or delete and answers
// the first such error.
func (s *Store) Sweep(ctx context.Context) (Swept, error) {
	var swept Swept
	var failed error
	note := func(err error) {
		if failed == nil && !errors.Is(err, fs.ErrNotExist) {
			failed = err
		}
	}
	for _, tree := range []string{string(Registry), string(Mirror), types} {
		_ = filepath.WalkDir(filepath.Join(s.root, tree), func(name string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				note(err)
				return nil
			}
			if entry.Type().IsRegular() && leftOver.MatchString(entry.Name()) {
				s.sweep(name, &swept, note)
			}
			return nil
		})
	}
	if ctx.Err() != nil {
		return swept, ctx.Err()
	}
	// One of these may be Writable's, at this moment. It does not mind.
	entries, err := os.ReadDir(s.root)
	if err != nil {
		note(err)
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && oldProbe.MatchString(entry.Name()) {
			s.sweep(filepath.Join(s.root, entry.Name()), &swept, note)
		}
	}
	return swept, failed
}

func (s *Store) sweep(name string, swept *Swept, note func(error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.temporaries[name] {
		return
	}
	info, err := os.Lstat(name)
	if err == nil {
		err = os.Remove(name)
	}
	if err != nil {
		note(err)
		return
	}
	swept.Files++
	swept.Bytes += info.Size()
}
