package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/artifactstore"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
)

// maxRefusal is how much of an answer other than 200 is kept for those who wait.
const maxRefusal = 64 * 1024

// download is one file on its way into the store, whoever asked for it.
type download struct {
	done chan struct{} // closed once outcome is set
	outcome
}

// outcome is what a download came to, for all who waited for it. The zero value
// is an answer that the store cannot take: each of them forwards for itself.
type outcome struct {
	stored  bool
	refused *refused
	failed  error
}

// refused is the upstream's answer when it was not a 200.
type refused struct {
	status int
	header http.Header
	body   []byte
}

// fromCache answers a cacheable path, on a GET after downloading the file when
// it is not held. It is false when the request has to be forwarded; then nothing
// was sent. That is a HEAD for a file that is not held, and whatever the disk
// does not do: a broken cache costs speed, not builds.
func (p *Proxy) fromCache(w http.ResponseWriter, r *http.Request, path string) bool {
	err := p.fromDisk(w, r, path)
	if err == nil {
		return true
	}
	if errors.Is(err, artifactstore.ErrNotHeld) {
		if r.Method == http.MethodHead {
			return false
		}
		got := p.fetch(r.Context(), path)
		switch {
		case got.failed != nil:
			stream.Plain(w, r, http.StatusBadGateway, "the upstream could not be reached: "+got.failed.Error()+"\n")
			return true
		case got.refused != nil:
			stream.Keep(w.Header(), got.refused.header, answerHeaders...)
			w.Header().Set("Content-Length", strconv.Itoa(len(got.refused.body)))
			w.WriteHeader(got.refused.status)
			_, _ = w.Write(got.refused.body)
			return true
		case !got.stored:
			return false
		}
		if err = p.fromDisk(w, r, path); err == nil {
			return true
		}
	}
	p.Log.Warn(fmt.Sprintf("artifacts: registry%s is cached and cannot be read (%v); forwarding", path, err))
	return false
}

// fromDisk answers with the held file: always the whole, whatever part or
// version of it was asked for. After an error nothing was sent.
func (p *Proxy) fromDisk(w http.ResponseWriter, r *http.Request, path string) error {
	hit, err := p.Store.Open(partOf(path), path)
	if err != nil {
		return err
	}
	defer func() { _ = hit.Close() }()
	contentType := hit.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(hit.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	_, err = stream.Copy(w, hit)
	if err == nil {
		return nil
	}
	if disk, ok := errors.AsType[*stream.ReadError](err); ok {
		if stream.Rewind(w) {
			return disk.Err
		}
		p.Log.Warn(fmt.Sprintf("artifacts: registry%s could not be read to its end (%v)", path, disk.Err))
	}
	stream.Abort()
	return nil
}

// fetch waits for the download of path, and begins it when there is none. ctx is
// the client's; when it ends, the client's request does, and the download goes on
// for the others and the next.
func (p *Proxy) fetch(ctx context.Context, path string) outcome {
	p.mu.Lock()
	d := p.downloads[path]
	if d == nil {
		if p.ctx.Err() != nil {
			p.mu.Unlock()
			return outcome{failed: errStopping}
		}
		d = &download{done: make(chan struct{})}
		p.downloads[path] = d
		p.running.Go(func() {
			d.outcome = p.download(path)
			p.mu.Lock()
			delete(p.downloads, path)
			p.mu.Unlock()
			close(d.done)
		})
	}
	p.mu.Unlock()
	select {
	case <-d.done:
	case <-ctx.Done():
		stream.Abort()
	}
	return d.outcome
}

func (p *Proxy) download(path string) outcome {
	// One that ended just before this one began may have brought it.
	if hit, err := p.Store.Open(partOf(path), path); err == nil {
		_ = hit.Close()
		return outcome{stored: true}
	}
	started := time.Now()
	resp, err := p.ask(p.ctx, http.MethodGet, path, http.Header{"Accept": {"*/*"}})
	if err != nil {
		p.Log.Warn(fmt.Sprintf("artifacts: registry%s: the upstream could not be reached (%v)", path, err))
		return outcome{failed: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusal+1))
		if err != nil {
			return outcome{failed: p.reason(err)}
		}
		if len(body) > maxRefusal {
			if resp.StatusCode < 300 {
				return outcome{} // cut short it would pass for a whole file
			}
			body = body[:maxRefusal]
		}
		return outcome{refused: &refused{resp.StatusCode, resp.Header, body}}
	}
	if why := unstorable(resp); why != "" {
		p.Log.Warn(fmt.Sprintf("artifacts: registry%s cannot be stored (%s); forwarding", path, why))
		return outcome{}
	}
	written, err := p.store(path, resp)
	if disk, ok := errors.AsType[*diskError](err); ok {
		p.Log.Warn(fmt.Sprintf("artifacts: registry%s cannot be stored (%v); forwarding", path, disk.err))
		return outcome{}
	}
	if errors.Is(err, errEmpty) {
		return outcome{}
	}
	if err != nil {
		err = p.reason(err)
		p.Log.Warn(fmt.Sprintf("artifacts: registry%s: the download failed (%v)", path, err))
		return outcome{failed: err}
	}
	if p.Store.MirrorOverCap() {
		select {
		case p.trimDue <- struct{}{}:
		default:
		}
	}
	p.Log.Info(fmt.Sprintf("artifacts: cached registry%s (%d bytes) in %d ms",
		path, written, time.Since(started).Milliseconds()))
	return outcome{stored: true}
}

// unstorable is why a 200 cannot be kept as the file, "" when it can.
func unstorable(resp *http.Response) string {
	switch {
	case encoded(resp.Header):
		return "it came with a Content-Encoding"
	case resp.ProtoMajor == 1 && resp.ContentLength < 0 && len(resp.TransferEncoding) == 0:
		return "only the connection's end says where it ends"
	}
	return ""
}

// errEmpty is a whole answer without a byte. It is not stored, because the store
// takes an empty file for one that a power cut emptied.
var errEmpty = errors.New("the upstream's file is empty")

type diskError struct{ err error }

func (e *diskError) Error() string { return e.err.Error() }

// store puts the answer's body in place once it is whole.
func (p *Proxy) store(path string, resp *http.Response) (int64, error) {
	file, err := p.Store.Create(partOf(path), path)
	if err != nil {
		return 0, &diskError{err}
	}
	defer file.Discard()
	body, digest, sum := io.Reader(resp.Body), baselineDigest(path), sha256.New()
	if digest != "" {
		body = io.TeeReader(body, sum)
	}
	written, err := stream.Copy(file, body)
	if disk, ok := errors.AsType[*stream.WriteError](err); ok {
		return written, &diskError{disk.Err}
	}
	if err != nil {
		return written, err
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		return written, fmt.Errorf("the upstream sent %d of %d bytes", written, resp.ContentLength)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); digest != "" && got != digest {
		return written, fmt.Errorf("the upstream sent bytes whose sha256 is %s", got)
	}
	if written == 0 {
		return 0, errEmpty
	}
	if err := file.Commit(resp.Header.Get("Content-Type")); err != nil {
		return written, &diskError{err}
	}
	return written, nil
}
