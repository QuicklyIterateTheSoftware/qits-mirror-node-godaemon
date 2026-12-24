package imagestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// WaitLimit is how long a request waits for another's fill of the same digest.
const WaitLimit = 30 * time.Minute

// Outcome is how a fill ended, for those who waited for it: held, or the status
// they answer instead, which is the upstream's own when it refused.
type Outcome struct {
	Held   bool
	Status int
	Reason string
}

// Running is a fill that another request leads.
type Running struct {
	done    chan struct{}
	outcome Outcome // set before done is closed
}

// Wait is the fill's outcome, or a 502 when it did not end within limit. The
// error is ctx's, when that ends first.
func (r *Running) Wait(ctx context.Context, limit time.Duration) (Outcome, error) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-r.done:
		return r.outcome, nil
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	case <-timer.C:
		return Outcome{Status: 502, Reason: "another request's fill did not end"}, nil
	}
}

// Begin starts the fill of hex, or answers the one that is running: exactly one
// of fill, running and err is set. The caller must end a fill it got, with Commit
// or Abandon.
func (s *Store) Begin(hex string) (fill *Fill, running *Running, err error) {
	if !isHex(hex) {
		return nil, nil, fmt.Errorf("not the hex of a sha256 digest: %q", hex)
	}
	s.mu.Lock()
	if running = s.fills[hex]; running != nil {
		s.mu.Unlock()
		return nil, running, nil
	}
	s.fills[hex] = &Running{done: make(chan struct{})}
	s.mu.Unlock()
	file, err := os.CreateTemp(s.tmp, hex+"-*.fill") // 0600, which the blob keeps
	if err != nil {
		s.end(hex, Outcome{Status: 502, Reason: "the cache cannot write: " + err.Error()})
		return nil, nil, err
	}
	return &Fill{store: s, hex: hex, file: file, sha: sha256.New()}, nil, nil
}

func (s *Store) end(hex string, o Outcome) {
	s.mu.Lock()
	r := s.fills[hex]
	delete(s.fills, hex)
	s.mu.Unlock()
	r.outcome = o
	close(r.done)
}

// Fill is one digest on its way into the store: an io.Writer of its bytes, then
// Commit or Abandon. It is for one goroutine at a time.
type Fill struct {
	store *Store
	hex   string
	file  *os.File
	sha   hash.Hash
	size  int64
	ended bool
}

// Write takes the next bytes. Its error is the disk's.
func (f *Fill) Write(p []byte) (int, error) {
	n, err := f.file.Write(p)
	f.sha.Write(p[:n])
	f.size += int64(n)
	return n, err
}

// Size is how many bytes were written so far.
func (f *Fill) Size() int64 { return f.size }

// MismatchError is a Commit of bytes that are not the digest that was asked for.
type MismatchError struct{ Want, Got string }

func (e *MismatchError) Error() string {
	return "the bytes are sha256:" + e.Got + ", not sha256:" + e.Want
}

// Commit ends the fill. When its bytes are the digest's they become visible, with
// mediaType beside them unless that is "" (a blob), and the store is brought back
// within its limit, which can take this very entry when it is not pinned.
// Otherwise nothing is kept, those who waited get a 502, and the error says why:
// a *MismatchError, or the disk's. from is the upstream's host, for the texts.
func (f *Fill) Commit(mediaType, from string) error {
	if f.ended {
		return errors.New("the fill of sha256:" + f.hex + " has ended")
	}
	if got := hex.EncodeToString(f.sha.Sum(nil)); got != f.hex {
		f.Abandon(502, "upstream "+from+" answered bytes that are not sha256:"+f.hex)
		f.store.log.Warn(fmt.Sprintf("discarded a fill of sha256:%s from %s: its bytes are sha256:%s", f.hex, from, got))
		return &MismatchError{Want: f.hex, Got: got}
	}
	if err := f.place(mediaType); err != nil {
		f.Abandon(502, "the cache cannot store it: "+err.Error())
		return err
	}
	f.ended = true
	f.store.end(f.hex, Outcome{Held: true, Status: 200})
	f.store.evict()
	return nil
}

func (f *Fill) place(mediaType string) error {
	s := f.store
	if err := f.file.Close(); err != nil {
		return err
	}
	if mediaType != "" {
		if err := f.placeType(mediaType); err != nil {
			return err
		}
	}
	err := touch(f.file.Name())
	if err == nil {
		err = os.Rename(f.file.Name(), s.blob(f.hex))
	}
	if err != nil {
		if !exists(s.blob(f.hex)) {
			_ = os.Remove(s.mediaType(f.hex))
		}
		return err
	}
	size := f.size + s.typeSize(f.hex)
	s.mu.Lock()
	defer s.mu.Unlock()
	if previous := s.index[f.hex]; previous != nil {
		s.total -= previous.size
	}
	s.clock++
	s.index[f.hex] = &entry{size, s.clock}
	s.total += size
	return nil
}

// placeType renames the media type into place, so that it is there before its
// blob and never half written.
func (f *Fill) placeType(mediaType string) error {
	temp := f.file.Name() + typeSuffix
	err := os.WriteFile(temp, []byte(mediaType), 0o666)
	if err == nil {
		err = os.Rename(temp, f.store.mediaType(f.hex))
	}
	if err != nil {
		_ = os.Remove(temp)
	}
	return err
}

// Abandon ends the fill with nothing kept; those who waited get status and
// reason. It does nothing once the fill has ended.
func (f *Fill) Abandon(status int, reason string) {
	if f.ended {
		return
	}
	f.ended = true
	_ = f.file.Close()
	if err := removeIfExists(f.file.Name()); err != nil {
		f.store.log.Warn(fmt.Sprintf("the image cache could not delete %s: %v", f.file.Name(), err))
	}
	f.store.end(f.hex, Outcome{Status: status, Reason: reason})
}

// Tee is a writer to the fill first and then to client, each chunk sent on at
// once. A client that fails gets nothing more, and the fill goes on. One that
// reads slowly holds the fill up, for as long as its writes may take.
func (f *Fill) Tee(client io.Writer) *Tee { return &Tee{fill: f, client: client} }

// Tee is made by Fill.Tee. It is for one goroutine at a time.
type Tee struct {
	fill   *Fill
	client io.Writer
	err    error
}

// Write fails only when the disk does.
func (t *Tee) Write(p []byte) (int, error) {
	n, err := t.fill.Write(p)
	if err == nil && t.err == nil {
		_, t.err = stream.WriteChunk(t.client, p)
	}
	return n, err
}

// ClientErr is why the client gets nothing more, nil while it does.
func (t *Tee) ClientErr() error { return t.err }
