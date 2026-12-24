package stream

import (
	"io"
	"sync"
)

// ChunkSize is the most that is read, held and written at once.
const ChunkSize = 64 * 1024

var buffers = sync.Pool{New: func() any { return new([ChunkSize]byte) }}

// ReadError is a Copy whose source failed. Its text is the cause's.
type ReadError struct{ Err error }

func (e *ReadError) Error() string { return e.Err.Error() }
func (e *ReadError) Unwrap() error { return e.Err }

// WriteError is a Copy whose destination failed. Its text is the cause's.
type WriteError struct{ Err error }

func (e *WriteError) Error() string { return e.Err.Error() }
func (e *WriteError) Unwrap() error { return e.Err }

// Copy copies src to dst until src ends, each chunk with WriteChunk as soon as
// it was read, and answers how many bytes dst took. An error is a *ReadError or
// a *WriteError.
//
// To also store or hash what passes, give a dst that does. When dst must
// outlive a client that leaves, that dst is where the client's error is dropped.
func Copy(dst io.Writer, src io.Reader) (int64, error) {
	buffer := buffers.Get().(*[ChunkSize]byte)
	defer buffers.Put(buffer)
	var total int64
	for {
		n, readErr := src.Read(buffer[:])
		if n > 0 {
			written, err := WriteChunk(dst, buffer[:n])
			total += int64(written)
			if err != nil {
				return total, &WriteError{err}
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, &ReadError{readErr}
		}
	}
}

// WriteChunk writes all of p to w and, when w is an answer, sends it on at once:
// git's progress and a slow upstream's bytes must not wait in a buffer.
func WriteChunk(w io.Writer, p []byte) (int, error) {
	n, err := w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, err
	}
	if f, ok := w.(interface{ FlushError() error }); ok {
		err = f.FlushError()
	}
	return n, err
}
