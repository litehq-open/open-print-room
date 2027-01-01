package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Logger writes timestamped lines to one rotating file. Callers must never
// pass a file name, file content or token. As a second guard, any secret given
// to NewLogger is replaced before it reaches the file.
type Logger struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	maxFiles int
	file     *os.File
	size     int64
	secrets  []string
}

// NewLogger opens (or creates) the log file at path, making its folder when
// needed. maxFiles includes the current file and its rotated copies.
func NewLogger(path string, maxBytes int64, maxFiles int, secrets ...string) (*Logger, error) {
	if maxBytes <= 0 {
		maxBytes = logMaxBytes
	}
	if maxFiles < 1 {
		maxFiles = logMaxFiles
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create log folder: %w", err)
	}
	l := &Logger{
		path:     path,
		maxBytes: maxBytes,
		maxFiles: maxFiles,
	}
	for _, s := range secrets {
		if s != "" {
			l.secrets = append(l.secrets, s)
		}
	}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Logger) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("read log file size: %w", err)
	}
	l.file = f
	l.size = info.Size()
	return nil
}

// Close closes the log file. It is safe to call more than once.
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

func (l *Logger) Info(msg string)  { l.write("INFO", msg) }
func (l *Logger) Warn(msg string)  { l.write("WARN", msg) }
func (l *Logger) Error(msg string) { l.write("ERROR", msg) }

func (l *Logger) write(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return
	}
	msg = l.redact(msg)
	msg = strings.ReplaceAll(msg, "\r", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	line := time.Now().UTC().Format(time.RFC3339) + " " + level + " " + msg + "\n"
	if l.size+int64(len(line)) > l.maxBytes {
		_ = l.rotate()
	}
	if l.file == nil {
		return
	}
	n, err := l.file.WriteString(line)
	if err == nil {
		l.size += int64(n)
	}
}

func (l *Logger) redact(msg string) string {
	for _, s := range l.secrets {
		msg = strings.ReplaceAll(msg, s, "[redacted]")
	}
	return msg
}

func (l *Logger) rotate() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	if l.maxFiles > 1 {
		oldest := fmt.Sprintf("%s.%d", l.path, l.maxFiles-1)
		_ = os.Remove(oldest)
		for i := l.maxFiles - 2; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", l.path, i)
			dst := fmt.Sprintf("%s.%d", l.path, i+1)
			_ = os.Rename(src, dst)
		}
		_ = os.Rename(l.path, l.path+".1")
	} else {
		_ = os.Remove(l.path)
	}
	return l.open()
}
