// Package stream holds what the three parts of the mirror share to pass bytes
// from an upstream to a client: the client for our own requests, the limits on
// both sides, and the one way to end an answer that went wrong.
//
// # Asking an upstream
//
// NewClient's client changes nothing on the way: no gzip of its own, no
// redirect followed, no proxy, HTTP/1.1 only, so parallel requests use parallel connections. It has no
// overall time limit, because a large file may take an hour. Send every request
// through Do instead of client.Do: Limits.Head bounds the wait for the answer's
// headers, Limits.Idle each wait for the next bytes of its body.
//
//	resp, err := stream.Do(client, req, stream.Limits{Head: 30 * time.Second, Idle: 30 * time.Second})
//	if err != nil { ... }        // *HeadError, or what the transport said; never the URL
//	defer resp.Body.Close()      // always: it also frees the limits
//
// The request's context is the third limit. A forwarded request uses the
// client's (r.Context(), which ends when the client leaves; for a request with a
// body only once that body was read to its end). A download that several
// clients wait for must not: it uses a context of its own.
//
// # Answering a client
//
// Serve with NewServer. The http.ResponseWriter its handlers get differs from
// net/http's in four ways:
//
//   - Status and headers leave with the first byte of the body, a flush or the
//     handler's return, not with WriteHeader. Until then Rewind takes them back.
//   - Every Write and Flush gets a new write deadline (ServerOptions.WriteLimit),
//     and a long Write one for each 64 KiB. Past it the write fails with a
//     *StalledError. So a slow client is served for as long as it reads, and one
//     that stops reading is cut. Never set http.Server.WriteTimeout.
//   - A Content-Type the handler did not set is not guessed; none is sent.
//   - Until a handler has returned, its connection can only end in a reset: when
//     the handler panics, when a write to the client failed, when the server is
//     closed. A truncated answer never looks whole, not even one that only the
//     connection's end delimits (HTTP/1.0).
//
// http.NewResponseController works on it (EnableFullDuplex, SetReadDeadline).
// It is for one goroutine at a time, like net/http's.
//
// The whole of a forwarded answer is then:
//
//	stream.Keep(w.Header(), resp.Header, "Content-Type", "Content-Length", "ETag")
//	w.WriteHeader(resp.StatusCode)
//	if _, err := stream.Copy(w, resp.Body); err != nil {
//		stream.Fail(w, r, http.StatusBadGateway, "the upstream failed: "+err.Error()+"\n")
//	}
//
// Fail answers with that status while nothing was sent, and resets the
// connection after that. It also ends the request of a client that is gone. A
// part with an error body of its own calls Rewind and, when that is false,
// Abort. Never just return after a failed Copy.
//
// Copy tells the two sides apart: *ReadError is the upstream's (or a local
// file's), *WriteError the client's.
//
// # What net/http still does by itself
//
// It drops Content-Type and Content-Length from a 304 and Content-Length from a
// 204. It answers 400 by itself, before any handler, to a request it cannot
// parse, "%zz" in the path among them. It closes the connection when a handler
// wrote less than its Content-Length. Without EnableFullDuplex it reads up to
// 256 KiB of an unread request body before the first byte of the answer.
//
// # Paths
//
// Route on RawTarget, never on http.ServeMux or r.URL.Path: both decode, and
// the mux redirects "//" and "..".
package stream
