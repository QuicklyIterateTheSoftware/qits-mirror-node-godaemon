package standin

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-mirror-node-godaemon/internal/logging"
)

// Log is what a daemon's logger wrote.
type Log struct {
	mu   sync.Mutex
	text bytes.Buffer
}

// Logger writes into l like the daemon's.
func (l *Log) Logger() *slog.Logger { return logging.New(l, slog.LevelInfo) }

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// Count is how many lines hold part.
func (l *Log) Count(part string) int { return strings.Count(l.String(), part) }
