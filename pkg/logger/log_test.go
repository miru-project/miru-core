package logger

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initIn(t *testing.T) (dir string, read func() string) {
	out, flags, stderr := log.Writer(), log.Flags(), os.Stderr
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	os.Stderr = null
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetFlags(flags)
		os.Stderr = stderr
		null.Close()
	})
	dir = t.TempDir()
	InitLog(dir)
	return dir, func() string {
		b, err := os.ReadFile(filepath.Join(dir, "miru_core.log"))
		require.NoError(t, err)
		return string(b)
	}
}

func TestStandardLoggerReachesFile(t *testing.T) {
	_, read := initIn(t)
	log.Println("from log")
	Println("from logger")
	assert.Contains(t, read(), " from log\n")
	assert.Equal(t, 1, strings.Count(read(), "from logger"))
}

func TestLinesAreSlim(t *testing.T) {
	_, read := initIn(t)
	for range 50 {
		Println("same")
	}
	Println("GET https://a.b/c?session_id=secret failed")
	Println(strings.Repeat("é", maxLine))
	got := read()
	assert.Equal(t, 1, strings.Count(got, "same"))
	assert.Contains(t, got, "(repeated 49 more times)")
	assert.NotContains(t, got, "secret")
	assert.Contains(t, got, "https://a.b/c?… failed")
	assert.Less(t, len(got), maxLine+500)
	assert.True(t, strings.ToValidUTF8(got, "") == got)
}

func TestFileStaysCappedAndKeepsNewest(t *testing.T) {
	dir, read := initIn(t)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 6000 {
				Printf("line %d %d %s", g, i, strings.Repeat("x", 80))
			}
		})
	}
	wg.Wait()
	Println("newest")
	got := read()
	assert.LessOrEqual(t, len(got), maxFileSize)
	assert.Greater(t, len(got), keepSize/2)
	assert.True(t, strings.HasSuffix(got, " newest\n"))
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		require.Regexp(t, `^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d `, line)
	}
	// earlier runs are kept
	InitLog(dir)
	assert.Contains(t, read(), " newest\n")
}

func BenchmarkPrintln(b *testing.B) {
	f, err := openCapped(filepath.Join(b.TempDir(), "l.log"))
	require.NoError(b, err)
	l := log.New(&lineWriter{out: []io.Writer{f}}, "", 0)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		l.Println("task", i, "failed: Get https://a.b/c?x=1: timeout")
	}
}
