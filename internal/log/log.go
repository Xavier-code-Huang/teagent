package log

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	mu      sync.Mutex
	dir     string
	curDay  string
	curFile *os.File
	stdout  io.Writer = os.Stdout
)

// Init configures the per-day log file directory. Logs are also tee'd to stdout.
func Init(logDir string) error {
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return err
	}
	mu.Lock()
	dir = logDir
	mu.Unlock()
	return nil
}

func rotate() error {
	day := time.Now().Format("2006-01-02")
	if day == curDay && curFile != nil {
		return nil
	}
	if curFile != nil {
		curFile.Close()
	}
	path := filepath.Join(dir, day+".log")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	curFile = f
	curDay = day
	return nil
}

// Logf writes a tagged line: "TS [tag] msg".
func Logf(tag, format string, args ...any) {
	mu.Lock()
	defer mu.Unlock()
	line := fmt.Sprintf("%s [%s] %s\n",
		time.Now().Format("2006-01-02T15:04:05"),
		tag,
		fmt.Sprintf(format, args...),
	)
	if dir != "" {
		_ = rotate()
		if curFile != nil {
			curFile.WriteString(line)
		}
	}
	stdout.Write([]byte(line))
}

func Infof(tag, format string, args ...any)  { Logf(tag, "INFO  "+format, args...) }
func Warnf(tag, format string, args ...any)  { Logf(tag, "WARN  "+format, args...) }
func Errorf(tag, format string, args ...any) { Logf(tag, "ERROR "+format, args...) }
