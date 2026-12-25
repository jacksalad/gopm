package common

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
)

// Version is the release version of gopm.
const Version = "1.3.1"

var (
	verbose atomic.Bool
	logMu   sync.Mutex
)

// SetVerbose sets the global verbose flag.
func SetVerbose(v bool) {
	verbose.Store(v)
}

func logf(level, format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	msg := fmt.Sprintf(format, args...)
	log.Printf("[%s] %s", level, msg)
}

// Sanitize replaces every non-printable rune with "_" so that peer-supplied
// strings (client names, addresses) cannot inject log lines or terminal
// escape sequences.
func Sanitize(s string) string {
	notPrintable := func(r rune) bool { return !unicode.IsPrint(r) }
	if strings.IndexFunc(s, notPrintable) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if notPrintable(r) {
			return '_'
		}
		return r
	}, s)
}

// Info logs an info-level message.
func Info(format string, args ...any) {
	logf("INFO", format, args...)
}

// Warn logs a warning-level message.
func Warn(format string, args ...any) {
	logf("WARN", format, args...)
}

// Error logs an error-level message.
func Error(format string, args ...any) {
	logf("ERROR", format, args...)
}

// Debug logs a debug-level message (only when verbose).
func Debug(format string, args ...any) {
	if verbose.Load() {
		logf("DEBUG", format, args...)
	}
}

// Fatal logs and exits.
func Fatal(format string, args ...any) {
	logf("FATAL", format, args...)
	os.Exit(1)
}
