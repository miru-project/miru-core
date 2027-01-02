package network

import (
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeedCountsWaitingOnly(t *testing.T) {
	clock := time.Unix(0, 0)
	m := &speedMeter{now: func() time.Time { return clock }}
	transfer := func(bytes int, took time.Duration) {
		m.begin()
		clock = clock.Add(took)
		m.end(bytes)
	}
	speed := func() int { s, _ := m.read(); return int(s) }

	assert.Zero(t, speed())
	for range 10 {
		transfer(100_000, 100*time.Millisecond)
		clock = clock.Add(time.Second) // the buffer is full
	}
	assert.Equal(t, 1_000_000, speed())

	// sound and picture at once: the time counts once
	m.begin()
	transfer(200_000, 100*time.Millisecond)
	m.end(0)
	assert.Greater(t, speed(), 1_000_000)

	// the server goes silent within a transfer
	m.begin()
	clock = clock.Add(10 * time.Second)
	assert.Less(t, speed(), 120_000)
	m.end(0)

	clock = clock.Add(speedStale + time.Second)
	assert.Zero(t, speed())
}

func TestSpeedOfPlayerNotOfDownloads(t *testing.T) {
	proxy := serveProxy(t)
	old := streamSpeed
	streamSpeed = &speedMeter{now: time.Now}
	t.Cleanup(func() { streamSpeed = old })
	site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(coreRequestHeader) != "" {
			t.Error("the core's own mark reached the site")
		}
		if r.URL.Path == "/l.m3u8" {
			io.WriteString(w, "#EXTM3U\n#EXTINF:2.5,\na.ts\n")
			return
		}
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Length", "500000")
		w.Write(make([]byte, 500_000))
	})
	_, body := fetch(t, BuildProxyURL(proxy, site.URL+"/l.m3u8", nil, ""))
	require.Len(t, links(body), 1)
	segment := links(body)[0]

	fetch(t, segment, coreRequestHeader, "1")
	speed, needed := streamSpeed.read()
	assert.Zero(t, speed)
	assert.Zero(t, needed)

	fetch(t, segment)
	speed, needed = streamSpeed.read()
	assert.InDelta(t, 1_500_000, speed, 600_000, fmt.Sprint(speed))
	assert.EqualValues(t, 200_000, needed)
}
