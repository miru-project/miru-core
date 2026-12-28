package logger

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"
)

// keep in step with lib/utils/core/log_file.dart
const (
	maxFileSize = 1 << 20
	keepSize    = maxFileSize / 2 // newest part kept by a trim
	maxLine     = 4 << 10
)

// session ids and API keys travel in URL queries
var urlQuery = regexp.MustCompile(`(https?://[^\s?"'<>]+)\?[^\s"'<>]+`)

func redact(b []byte) []byte {
	return urlQuery.ReplaceAll(b, []byte("${1}?…"))
}

// cappedFile appends to one file and drops the oldest half at maxFileSize.
// Unbuffered: the lines right before a fatal crash matter most.
type cappedFile struct {
	path string
	file *os.File
	size int64
}

func openCapped(path string) (*cappedFile, error) {
	c := &cappedFile{path: path}
	return c, c.open()
}

func (c *cappedFile) open() error {
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	c.file, c.size = f, 0
	if st, err := f.Stat(); err == nil {
		c.size = st.Size()
	}
	return nil
}

func (c *cappedFile) Write(p []byte) (int, error) {
	if c.file == nil {
		return 0, os.ErrClosed
	}
	if c.size > 0 && c.size+int64(len(p)) > maxFileSize {
		if err := c.trim(); err != nil {
			return 0, err
		}
	}
	n, err := c.file.Write(p)
	c.size += int64(n)
	return n, err
}

func (c *cappedFile) trim() error {
	tail := c.tail()
	c.file.Close()
	c.file = nil
	// tail lost at worst, never the size limit
	if err := os.WriteFile(c.path, tail, 0o644); err != nil {
		return err
	}
	return c.open()
}

// tail is the newest keepSize bytes, from the start of a line
func (c *cappedFile) tail() []byte {
	f, err := os.Open(c.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if c.size > keepSize {
		if _, err := f.Seek(-keepSize, io.SeekEnd); err != nil {
			return nil
		}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	if i := bytes.IndexByte(b, '\n'); c.size > keepSize && i >= 0 {
		b = b[i+1:]
	}
	return b
}

// lineWriter is the output of the standard logger, one Write per entry
type lineWriter struct {
	mu      sync.Mutex
	out     []io.Writer
	last    string
	repeats int
}

func (w *lineWriter) Write(p []byte) (int, error) {
	line := bytes.TrimRight(p, "\n")
	if len(line) > maxLine {
		cut := maxLine
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = fmt.Appendf(nil, "%s… (%d bytes cut)", line[:cut], len(line)-cut)
	}
	line = redact(line)

	w.mu.Lock()
	defer w.mu.Unlock()
	if string(line) == w.last {
		w.repeats++
		return len(p), nil
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	var entry []byte
	if w.repeats > 0 {
		entry = fmt.Appendf(nil, "%s (repeated %d more times)\n", now, w.repeats)
	}
	entry = fmt.Appendf(entry, "%s %s\n", now, line)
	w.last, w.repeats = string(line), 0
	for _, out := range w.out {
		_, _ = out.Write(entry)
	}
	return len(p), nil
}
