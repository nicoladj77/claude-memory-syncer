// Package logx is a tiny logger that writes to stderr and to a log file.
package logx

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

var (
	mu      sync.Mutex
	file    io.Writer
	Quiet   bool // suppress stderr output (used by hooks)
	Verbose bool
)

// SetFile directs log output to the given path in addition to stderr.
func SetFile(path string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	mu.Lock()
	file = f
	mu.Unlock()
}

func write(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("%s %s %s\n", time.Now().UTC().Format(time.RFC3339), level, msg)
	mu.Lock()
	defer mu.Unlock()
	if file != nil {
		_, _ = io.WriteString(file, line)
	}
	if !Quiet {
		_, _ = io.WriteString(os.Stderr, msg+"\n")
	}
}

func Infof(format string, args ...any)  { write("INFO", format, args...) }
func Warnf(format string, args ...any)  { write("WARN", "warning: "+format, args...) }
func Errorf(format string, args ...any) { write("ERROR", "error: "+format, args...) }
func Debugf(format string, args ...any) {
	if Verbose {
		write("DEBUG", format, args...)
	}
}
