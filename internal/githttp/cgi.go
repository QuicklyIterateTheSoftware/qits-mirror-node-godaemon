package githttp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const maxHead = 64 * 1024

// readHead reads the CGI header block and answers the status, the other headers,
// and the body. As in Java, a line without a colon is skipped, and no Status line
// means 200.
func readHead(out io.Reader) (status int, headers [][2]string, body io.Reader, err error) {
	in := bufio.NewReaderSize(out, maxHead)
	status = 200
	for total, lines := 0, 0; ; lines++ {
		raw, err := in.ReadSlice('\n')
		total += len(raw)
		if errors.Is(err, bufio.ErrBufferFull) || total > maxHead {
			return 0, nil, nil, fmt.Errorf("git http-backend's header block is over %d", maxHead)
		}
		if err == io.EOF {
			return 0, nil, nil, errors.New("git http-backend wrote no CGI header block")
		}
		if err != nil {
			return 0, nil, nil, err
		}
		line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		if line == "" {
			if lines == 0 {
				return 0, nil, nil, errors.New("git http-backend wrote an empty CGI header block")
			}
			return status, headers, in, nil
		}
		name, value, found := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !found || name == "" {
			continue
		}
		if strings.ContainsAny(name, " \t") {
			return 0, nil, nil, fmt.Errorf("git http-backend wrote a header that is not one: %s", line)
		}
		if !strings.EqualFold(name, "Status") {
			headers = append(headers, [2]string{name, value})
			continue
		}
		code, _, _ := strings.Cut(value, " ")
		status, err = strconv.Atoi(code)
		if err != nil || status < 200 || status > 599 {
			return 0, nil, nil, fmt.Errorf("git http-backend wrote a Status that is not one: %s", value)
		}
	}
}
