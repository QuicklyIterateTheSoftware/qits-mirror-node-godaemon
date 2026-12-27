package standin

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// NotFound is a host that no hosts file and no real name server knows.
const NotFound = "idp.qits.invalid"

// Names is a name server on a UDP port of loopback. It knows the root, and
// the host of Finds.
type Names struct {
	Address string
	Port    uint16

	mu     sync.Mutex
	host   string
	silent bool
	code   byte
	wrong  bool
	asked  int
}

// StartNames starts one at address. Port 0 is one that the kernel picks; the servers
// of one resolv.conf share theirs.
func StartNames(t testing.TB, address string, port uint16) *Names {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(address), Port: int(port)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	n := &Names{Address: address, Port: uint16(c.LocalAddr().(*net.UDPAddr).Port)}
	go n.serve(c)
	return n
}

// Finds makes host one that is found, at 127.0.0.1.
func (n *Names) Finds(host string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.host = host
}

// Silent makes the server read on without an answer, or answer again.
func (n *Names) Silent(yes bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.silent = yes
}

// Code is the rcode of every answer from now on, such as 2 for SERVFAIL.
func (n *Names) Code(code byte) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.code = code
}

// WrongID makes every answer one to another question.
func (n *Names) WrongID() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.wrong = true
}

// Asked counts the questions for the root, answered or not.
func (n *Names) Asked() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.asked
}

func (n *Names) serve(c *net.UDPConn) {
	buffer := make([]byte, 1500)
	for {
		size, from, err := c.ReadFromUDPAddrPort(buffer)
		if err != nil {
			return
		}
		if reply := n.answer(buffer[:size]); reply != nil {
			_, _ = c.WriteToUDPAddrPort(reply, from)
		}
	}
}

// answer is nil for silence, also about what is no question.
func (n *Names) answer(query []byte) []byte {
	const header = 12
	if len(query) < header || query[2]&0x80 != 0 || binary.BigEndian.Uint16(query[4:]) != 1 {
		return nil
	}
	name, rest := "", query[header:]
	for len(rest) > 0 && rest[0] != 0 {
		if len(rest) <= int(rest[0]) {
			return nil
		}
		name, rest = name+string(rest[1:1+rest[0]])+".", rest[1+rest[0]:]
	}
	if len(rest) < 5 {
		return nil
	}
	question := query[header : len(query)-len(rest)+5]
	kind := binary.BigEndian.Uint16(rest[1:])

	n.mu.Lock()
	defer n.mu.Unlock()
	if name == "" {
		n.asked++
	}
	if n.silent {
		return nil
	}
	code, answers := n.code, byte(0)
	known := name == "" || n.host != "" && strings.EqualFold(name, n.host+".")
	if !known && code == 0 {
		code = 3 // no such name
	}
	if known && name != "" && kind == 1 && code == 0 {
		answers = 1
	}
	reply := append(bytes.Clone(query[:2]), 0x81, 0x80|code, 0, 1, 0, answers, 0, 0, 0, 0)
	reply = append(reply, question...)
	if answers == 1 { // the question's name, A, IN, 60 s, 4 bytes
		reply = append(reply, 0xc0, header, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
	}
	if n.wrong {
		reply[0]++
	}
	return reply
}

// ResolvConf writes a resolv.conf that names the servers, and answers its path.
func ResolvConf(t testing.TB, servers ...string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "resolv.conf")
	NameServers(t, file, servers...)
	return file
}

// NameServers has the file name these servers and no other.
func NameServers(t testing.TB, file string, servers ...string) {
	t.Helper()
	text := "# made by docker\nsearch lan\n"
	for _, server := range servers {
		text += "nameserver " + server + "\n"
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
