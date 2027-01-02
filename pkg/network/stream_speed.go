package network

import (
	"encoding/json"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
)

const (
	speedWindow = 2 * time.Second // of waiting, the newest that count
	speedSlice  = 250 * time.Millisecond
	speedStale  = 3 * time.Second // without a transfer there is no speed
)

// speedMeter measures how fast servers deliver. Only the time in which at least
// one transfer waits for its server counts, so a full buffer is not slowness,
// and a transfer that stands still pulls the speed down while it does.
type speedMeter struct {
	sync.Mutex
	now    func() time.Time
	active int
	since  time.Time // the last change of anything

	slices []speedSample // newest last
	needed []float64     // bytes per second of the last segments
}

type speedSample struct {
	bytes int64
	busy  time.Duration
}

var streamSpeed = &speedMeter{now: time.Now}

// settle books the time since the last change.
func (m *speedMeter) settle() {
	now := m.now()
	elapsed := now.Sub(m.since)
	m.since = now
	if m.active == 0 {
		if elapsed > speedStale {
			m.slices = nil
		}
		return
	}
	if n := len(m.slices); n == 0 || m.slices[n-1].busy >= speedSlice {
		m.slices = append(m.slices, speedSample{})
	}
	m.slices[len(m.slices)-1].busy += elapsed
	_, busy := m.total()
	for len(m.slices) > 1 && busy-m.slices[0].busy >= speedWindow {
		busy -= m.slices[0].busy
		m.slices = m.slices[1:]
	}
}

func (m *speedMeter) total() (bytes int64, busy time.Duration) {
	for _, s := range m.slices {
		bytes += s.bytes
		busy += s.busy
	}
	return bytes, busy
}

func (m *speedMeter) begin() {
	m.Lock()
	defer m.Unlock()
	m.settle()
	m.active++
}

func (m *speedMeter) end(bytes int) {
	m.Lock()
	defer m.Unlock()
	m.settle()
	m.active--
	m.slices[len(m.slices)-1].bytes += int64(bytes)
}

// segment notes what one segment asks for. Sound in a playlist of its own asks
// for far less, so the largest of the last few is the picture's.
func (m *speedMeter) segment(bytes int64, seconds float64) {
	if bytes <= 0 || seconds <= 0 {
		return
	}
	m.Lock()
	defer m.Unlock()
	m.needed = append(m.needed, float64(bytes)/seconds)
	if len(m.needed) > 4 {
		m.needed = m.needed[1:]
	}
}

// read returns both in bytes per second, 0 for unknown.
func (m *speedMeter) read() (speed, needed float64) {
	m.Lock()
	defer m.Unlock()
	m.settle()
	if len(m.slices) == 0 {
		return 0, 0
	}
	if bytes, busy := m.total(); busy >= speedSlice {
		speed = float64(bytes) / busy.Seconds()
	}
	if len(m.needed) > 0 {
		needed = slices.Max(m.needed)
	}
	return speed, needed
}

// meteredBody counts what the player's stream receives.
type meteredBody struct{ io.ReadCloser }

func (b meteredBody) Read(p []byte) (n int, err error) {
	streamSpeed.begin()
	defer func() { streamSpeed.end(n) }()
	return b.ReadCloser.Read(p)
}

// StreamSpeed answers how fast the playing stream arrives and how fast it has
// to, in bytes per second, and what automatic quality does.
func StreamSpeed(ctx *fasthttp.RequestCtx) {
	speed, needed := streamSpeed.read()
	ctx.SetContentType("application/json")
	size, adapts := autoState()
	json.NewEncoder(ctx).Encode(map[string]any{
		"speed": int64(speed), "needed": int64(needed),
		"size": size, "adapts": adapts,
	})
}
