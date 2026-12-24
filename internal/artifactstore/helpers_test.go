package artifactstore

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const jar = "/artifacts/maven/maven/eu/wohlben/demo/1.0/demo-1.0.jar"

func newStore(t *testing.T) *Store {
	t.Helper()
	return prepared(t, New(filepath.Join(t.TempDir(), "artifacts"), 1<<62, nil))
}

func prepared(t *testing.T, s *Store) *Store {
	t.Helper()
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	return s
}

func put(t *testing.T, s *Store, part Part, path, body, contentType string) {
	t.Helper()
	d := create(t, s, part, path, body)
	if err := d.Commit(contentType); err != nil {
		t.Fatal(err)
	}
}

func create(t *testing.T, s *Store, part Part, path, body string) *Download {
	t.Helper()
	d, err := s.Create(part, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Discard)
	if _, err := io.WriteString(d, body); err != nil {
		t.Fatal(err)
	}
	return d
}

func mustOpen(t *testing.T, s *Store, part Part, path string) *Hit {
	t.Helper()
	hit, err := s.Open(part, path)
	if err != nil {
		t.Fatal(path, err)
	}
	t.Cleanup(func() { _ = hit.Close() })
	return hit
}

// content is what the cache answers for path, "" and false when it has none.
func content(t *testing.T, s *Store, part Part, path string) (body, contentType string, held bool) {
	t.Helper()
	hit, err := s.Open(part, path)
	if err != nil {
		if err != ErrNotHeld {
			t.Fatal(err)
		}
		return "", "", false
	}
	defer func() { _ = hit.Close() }()
	bytes, err := io.ReadAll(hit)
	if err != nil || int64(len(bytes)) != hit.Size {
		t.Fatal(len(bytes), hit.Size, err)
	}
	return string(bytes), hit.ContentType, true
}

func on(s *Store, name string) string { return filepath.Join(s.Root(), name) }

func write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setTime(t *testing.T, name string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(name, at, at); err != nil {
		t.Fatal(err)
	}
}

func modified(t *testing.T, name string) time.Time {
	t.Helper()
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func there(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

// unfinishedFiles are the temporary files on the volume.
func unfinishedFiles(t *testing.T, s *Store) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(s.Root(), func(name string, entry os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(entry.Name(), ".") && entry.Type().IsRegular() {
			names = append(names, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// idle fails when something is still held, registered or left on the disk.
func idle(t *testing.T, s *Store) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if left := unfinishedFiles(t, s); len(s.held) != 0 || len(s.temporaries) != 0 || left != nil {
		t.Error(s.held, s.temporaries, left)
	}
}

// readOnly takes the write bit from a directory for the test's length.
func readOnly(t *testing.T, name string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	if err := os.Chmod(name, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(name, 0o755) })
}
