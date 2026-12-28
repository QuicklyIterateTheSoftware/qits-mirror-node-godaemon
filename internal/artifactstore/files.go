package artifactstore

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Hit is a cached file, open for reading. It stays readable whatever happens to
// its name. Close it.
type Hit struct {
	// Size is how many bytes Read gives before io.EOF; a file that turns out
	// shorter ends in io.ErrUnexpectedEOF.
	Size int64
	// ContentType is the header's bytes as the upstream sent them, "" for none.
	ContentType string

	file    *os.File
	left    int64
	release func()
}

// Open answers the cached file: ErrNotHeld when there is none or it has no bytes,
// which is what a power cut can leave; any other error when there is one that
// cannot be opened. A read of a mirror/ file is noted in its mtime, at most every
// ten minutes.
func (s *Store) Open(part Part, p string) (*Hit, error) {
	name, typeFile, err := s.locate(part, p)
	if err != nil {
		return nil, ErrNotHeld
	}
	s.hold(name) // before looking, so that nothing is deleted between the two
	hit, err := open(name, typeFile)
	if err != nil {
		s.release(name)
		return nil, err
	}
	hit.release = sync.OnceFunc(func() {
		_ = hit.file.Close()
		s.release(name)
	})
	if part == Mirror {
		s.touch(name)
	}
	return hit, nil
}

func open(name, typeFile string) (*Hit, error) {
	// Asked before opening: opening a pipe would wait for a writer.
	if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
		return nil, ErrNotHeld
	}
	contentType, err := readType(typeFile)
	if err != nil {
		return nil, ErrNotHeld // it is downloaded again, which replaces the type
	}
	file, err := os.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotHeld
	}
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if info.Size() == 0 {
		_ = file.Close()
		return nil, ErrNotHeld
	}
	return &Hit{Size: info.Size(), ContentType: contentType, file: file, left: info.Size()}, nil
}

func (s *Store) touch(name string) {
	now := s.now()
	info, err := os.Stat(name)
	if err == nil && info.ModTime().UnixMilli() < now.Add(-touchEvery).UnixMilli() {
		// A failure costs the file its place in the order, no more.
		_ = setModified(name, now)
	}
}

func setModified(name string, at time.Time) error {
	return os.Chtimes(name, time.Time{}, time.UnixMilli(at.UnixMilli()))
}

func (h *Hit) Read(p []byte) (int, error) {
	if h.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > h.left {
		p = p[:h.left]
	}
	n, err := h.file.Read(p)
	h.left -= int64(n)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// Close lets go of the file. A second Close does nothing.
func (h *Hit) Close() error {
	h.release()
	return nil
}

// Download is a file on its way into the cache. Write it, then Commit it; defer
// Discard, which does nothing after a Commit.
type Download struct {
	store          *Store
	part           Part
	name, typeFile string
	temporary      string
	file           *os.File
	written        int64
	failed         error
	discard        func()
}

// Create starts a download of p. See PlaceError.
func (s *Store) Create(part Part, p string) (*Download, error) {
	name, typeFile, err := s.locate(part, p)
	if err != nil {
		return nil, &PlaceError{err}
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o777); err != nil {
		return nil, &PlaceError{err}
	}
	temporary := s.temporary(name)
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		s.drop(temporary)
		return nil, err
	}
	s.hold(name)
	d := &Download{store: s, part: part, name: name, typeFile: typeFile, temporary: temporary, file: file}
	d.discard = sync.OnceFunc(func() {
		_ = d.file.Close()
		s.drop(temporary)
		s.release(name)
	})
	return d, nil
}

// Write appends to the file. After a failed Write there is no Commit.
func (d *Download) Write(p []byte) (int, error) {
	n, err := d.file.Write(p)
	d.written += int64(n)
	if err != nil {
		d.failed = err
	}
	return n, err
}

// Commit puts the file in place, replacing one that is there, and ends the
// download either way. The caller has checked that it is whole. contentType is
// the upstream's header as it came, "" for none.
func (d *Download) Commit(contentType string) error {
	defer d.discard()
	if err := errors.Join(d.failed, d.file.Close()); err != nil {
		return err
	}
	s := d.store
	if err := os.MkdirAll(filepath.Dir(d.typeFile), 0o777); err != nil {
		return err
	}
	temporaryType := s.temporary(d.typeFile)
	defer s.drop(temporaryType)
	if err := os.WriteFile(temporaryType, typeText(contentType), 0o666); err != nil {
		return err
	}
	if err := s.place(d, temporaryType); err != nil {
		return err
	}
	if d.part == Mirror {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.mirrorBytes >= 0 {
			s.mirrorBytes += d.written
		}
	}
	return nil
}

func (s *Store) place(d *Download, temporaryType string) error {
	s.placing.Lock()
	defer s.placing.Unlock()
	if err := os.Rename(temporaryType, d.typeFile); err != nil {
		return err
	}
	// The moment it is put in place, not that of its last byte.
	if err := setModified(d.temporary, s.now()); err != nil {
		return err
	}
	return os.Rename(d.temporary, d.name)
}

// Discard ends the download and deletes what was written. After a Commit, or a
// second time, it does nothing.
func (d *Download) Discard() { d.discard() }
