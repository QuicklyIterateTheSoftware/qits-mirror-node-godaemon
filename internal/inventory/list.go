package inventory

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/stream"
	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/token"
)

const (
	// answerLimit bounds the wait for an answer's headers, and each wait for more
	// of its body.
	answerLimit = 60 * time.Second
	// maxPage is the largest page that is read, in bytes. A real one has at most
	// 5000 entries.
	maxPage = 32 << 20
	// maxEntries bounds the memory: a list is held whole, and the held files' names
	// beside it. 300,000 of each take 200 MB, and the container has 512 MiB.
	maxEntries = 500_000
	// maxRefusal is what is read of a refusal's body for its message.
	maxRefusal = 64 << 10
)

// kind is one of qits-artifacts' two lists.
type kind struct {
	path  string
	field string
	odd   func(entry string) bool // is no entry this list can have
}

var (
	files   = kind{"/artifacts/api/inventory/files", "paths", oddPath}
	digests = kind{"/artifacts/api/inventory/digests", "digests", oddDigest}
)

// oddPath: the list names files as a client asks for them, but never escaped. In
// any other form no held file would be found in it, and all would be deleted. A
// "%" alone is no escape: a Maven file may have one in its name.
func oddPath(entry string) bool {
	return !strings.HasPrefix(entry, "/artifacts/") || path.Clean(entry) != entry ||
		strings.ContainsAny(entry, "\\\x00") || escape.MatchString(entry)
}

var escape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// An image may name layers by the longer digests. The cache holds none of those.
var listedDigest = regexp.MustCompile(`^(sha256:[0-9a-f]{64}|sha384:[0-9a-f]{96}|sha512:[0-9a-f]{128})$`)

func oddDigest(entry string) bool { return !listedDigest.MatchString(entry) }

// reader reads lists. Java: Inventory.
type reader struct {
	client     *http.Client
	tokens     *token.Source
	origin     string
	limits     stream.Limits
	maxPage    int64
	maxEntries int
}

// read answers every entry of a list and its number of pages. Whatever is odd
// about any page is an error: a list that is not whole must not be compared with
// what is held.
func (r *reader) read(ctx context.Context, k kind) (map[string]struct{}, int, error) {
	entries := map[string]struct{}{}
	page := r.origin + k.path
	for pages := 1; ; pages++ {
		names, next, err := r.page(ctx, page, k)
		if err != nil {
			return nil, pages, fmt.Errorf("%s %w", page, err)
		}
		for _, name := range names {
			if _, twice := entries[name]; twice {
				return nil, pages, fmt.Errorf("%s answered an entry a second time (%.200q)", page, name)
			}
			entries[name] = struct{}{}
		}
		if len(entries) > r.maxEntries {
			return nil, pages, fmt.Errorf("%s is past %d entries", page, r.maxEntries)
		}
		if next == "" {
			if len(entries) == 0 {
				return nil, pages, fmt.Errorf("%s names nothing at all", page)
			}
			return entries, pages, nil
		}
		// The cursor is the page's last entry. Any other one could skip entries or
		// go round for ever.
		if len(names) == 0 || next != names[len(names)-1] {
			return nil, pages, fmt.Errorf("%s answered a next cursor that does not move on", page)
		}
		page = r.origin + k.path + "?after=" + url.QueryEscape(next)
	}
}

// page answers one page's entries and the next one's cursor, "" after the last.
// An error continues a sentence that begins with the page's url.
func (r *reader) page(ctx context.Context, pageURL string, k kind) (names []string, next string, err error) {
	status, body, used, err := r.send(ctx, pageURL)
	if err == nil && status == http.StatusUnauthorized {
		// A token that was revoked or rotated before its expiry: one new one, whose
		// answer is believed.
		r.tokens.Drop(used)
		status, body, _, err = r.send(ctx, pageURL)
	}
	if err != nil {
		return nil, "", fmt.Errorf("could not be read (%w)", err)
	}
	if status != http.StatusOK {
		return nil, "", fmt.Errorf("answered %d%s", status, message(body))
	}
	// json/v2, because it refuses a field that is there twice and bytes that are
	// not UTF-8, and takes no field for another that differs only in case.
	var fields map[string]jsontext.Value
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return nil, "", errors.New("answered something that is not a JSON object")
	}
	if fields[k.field].Kind() != '[' {
		return nil, "", fmt.Errorf("answered no %s array", k.field)
	}
	if json.Unmarshal(fields[k.field], &names) != nil {
		return nil, "", errors.New("answered an entry that is not a string")
	}
	for _, name := range names {
		if k.odd(name) { // null decodes to "", which is odd
			return nil, "", fmt.Errorf("answered an odd entry (%.200q)", name)
		}
	}
	cursor, there := fields["next"]
	if !there {
		return nil, "", errors.New("answered no next cursor")
	}
	if cursor.Kind() == 'n' {
		return names, "", nil
	}
	if json.Unmarshal(cursor, &next) != nil || next == "" {
		return nil, "", errors.New("answered a next cursor that does not move on")
	}
	return names, next, nil
}

// send answers the status, the body and the token it used.
func (r *reader) send(ctx context.Context, pageURL string) (int, []byte, string, error) {
	bearer, err := r.tokens.Token(ctx)
	if err != nil {
		return 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := stream.Do(r.client, req, r.limits)
	if err != nil {
		return 0, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusal)) // the status alone says enough
		return resp.StatusCode, body, bearer, nil
	}
	if t, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || t != "application/json" {
		return 0, nil, "", fmt.Errorf("its type is %.100q", resp.Header.Get("Content-Type"))
	}
	var body bytes.Buffer
	n, err := io.Copy(&body, io.LimitReader(resp.Body, r.maxPage+1))
	if err != nil {
		return 0, nil, "", fmt.Errorf("the answer broke off: %w", err)
	}
	if n > r.maxPage {
		return 0, nil, "", fmt.Errorf("it is over %d bytes", r.maxPage)
	}
	return resp.StatusCode, body.Bytes(), bearer, nil
}

// message is a refusal's own, for the log line, "" when it has none.
func message(body []byte) string {
	var refusal map[string]any
	if json.Unmarshal(body, &refusal) != nil {
		return ""
	}
	text, _ := refusal["message"].(string)
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if line := []rune(text); len(line) > 200 {
		text = string(line[:200]) + "…"
	}
	return ": " + text
}
