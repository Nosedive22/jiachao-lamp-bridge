package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Logger struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	console    io.Writer
	file       *os.File
	curSize    int64
}

func NewLogger(path string, maxSizeMB, maxBackups int, console io.Writer) (*Logger, error) {
	l := &Logger{
		path:       path,
		maxBytes:   int64(maxSizeMB) * 1024 * 1024,
		maxBackups: maxBackups,
		console:    console,
	}
	if path != "" {
		if err := l.openFileLocked(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *Logger) openFileLocked() error {
	if dir := filepath.Dir(l.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.file = f
	l.curSize = info.Size()
	return nil
}

func (l *Logger) rotateLocked() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	// Remove oldest backup
	oldest := fmt.Sprintf("%s.%d", l.path, l.maxBackups)
	_ = os.Remove(oldest)

	// Shift backups down: .(n-1) -> .n
	for i := l.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", l.path, i)
		dst := fmt.Sprintf("%s.%d", l.path, i+1)
		_ = os.Rename(src, dst)
	}
	// Current log -> .1
	_ = os.Rename(l.path, l.path+".1")

	return l.openFileLocked()
}

func (l *Logger) write(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().Format("2006-01-02 15:04:05.000")
	line := fmt.Sprintf("%s %s %s\n", ts, level, msg)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.console != nil {
		_, _ = io.WriteString(l.console, line)
	}
	if l.file != nil {
		if l.maxBytes > 0 && l.curSize+int64(len(line)) > l.maxBytes {
			_ = l.rotateLocked()
		}
		if l.file != nil {
			n, err := l.file.WriteString(line)
			if err == nil {
				l.curSize += int64(n)
			}
		}
	}
}

func (l *Logger) Info(format string, args ...any)  { l.write("INFO", format, args...) }
func (l *Logger) Warn(format string, args ...any)  { l.write("WARN", format, args...) }
func (l *Logger) Error(format string, args ...any) { l.write("ERROR", format, args...) }

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		return err
	}
	return nil
}
