package network

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.nhat.io/cookiejar"
)

// tlsServer counts the connections made to it.
func tlsServer(t *testing.T, http2 bool, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	jar = cookiejar.NewPersistentJar(cookiejar.WithFilePath(filepath.Join(t.TempDir(), "cookies")))
	var conns atomic.Int32
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = http2
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s, &conns
}

func tlsOption(timeout int) *RequestOptions {
	return &RequestOptions{Timeout: timeout, TLSConfig: &TLSConfig{InsecureSkipVerify: true}}
}

func ok(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }

func TestTLSClientKeepsItsConnection(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		s, conns := tlsServer(t, http2, ok)
		for range 5 {
			res, err := requestWithTLSClient(s.URL, tlsOption(0))
			require.NoError(t, err)
			assert.Equal(t, "ok", res.Body)
		}
		assert.EqualValues(t, 1, conns.Load(), "http2=%v", http2)
		// another identity never shares it
		other := tlsOption(0)
		other.TLSConfig.Profile = "firefox_133"
		_, err := requestWithTLSClient(s.URL, other)
		require.NoError(t, err)
		assert.EqualValues(t, 2, conns.Load(), "http2=%v", http2)
	}
}

func TestTLSClientConcurrentUse(t *testing.T) {
	s, _ := tlsServer(t, true, ok)
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			res, err := requestWithTLSClient(s.URL, tlsOption(0))
			if assert.NoError(t, err) {
				assert.Equal(t, "ok", res.Body)
			}
		})
	}
	wg.Wait()
}

func TestTLSClientSurvivesClosedConnection(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		s, _ := tlsServer(t, http2, ok)
		for range 3 {
			_, err := requestWithTLSClient(s.URL, tlsOption(0))
			require.NoError(t, err, "http2=%v", http2)
			s.CloseClientConnections()
		}
	}
}

// After a timeout the connection may be dead: the next request opens its own.
func TestTLSClientDropsConnectionAfterTimeout(t *testing.T) {
	var hang atomic.Bool
	s, conns := tlsServer(t, true, func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			<-r.Context().Done()
			return
		}
		ok(w, r)
	})
	_, err := requestWithTLSClient(s.URL, tlsOption(0))
	require.NoError(t, err)
	hang.Store(true)
	_, err = requestWithTLSClient(s.URL, tlsOption(1000))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	hang.Store(false)
	_, err = requestWithTLSClient(s.URL, tlsOption(0))
	require.NoError(t, err)
	assert.EqualValues(t, 2, conns.Load())
}

// A site that accepts and then says nothing holds up no other site.
func TestTLSClientSlowHostBlocksNoOther(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer silent.Close()
	s, _ := tlsServer(t, true, ok)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = requestWithTLSClient("https://"+silent.Addr().String(), tlsOption(2000))
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	_, err = requestWithTLSClient(s.URL, tlsOption(0))
	require.NoError(t, err)
	assert.Less(t, time.Since(start), time.Second)
	<-done
}

// A player that skips ahead closes its stream: the connection stays.
func TestTLSStreamClosedEarlyKeepsConnection(t *testing.T) {
	s, conns := tlsServer(t, true, func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 16<<10)); err != nil {
				return
			}
		}
	})
	option := tlsOption(0)
	for range 4 {
		ctx, cancel := context.WithCancelCause(context.Background())
		res, release, err := doTLS(ctx, s.URL, option)
		require.NoError(t, err)
		body := &tlsBody{ReadCloser: res.Body, ctx: ctx, release: release}
		_, err = io.ReadFull(body, make([]byte, 64<<10))
		require.NoError(t, err)
		cancel(nil)
		_, _ = io.ReadAll(body)
		body.Close()
	}
	assert.EqualValues(t, 1, conns.Load())
}

func TestTLSClientsAreBounded(t *testing.T) {
	for i := range maxTLSClients + 10 {
		_, _, err := acquireTLSClient(tlsClientKey{origin: time.Duration(i).String()})
		require.NoError(t, err)
	}
	assert.Len(t, tlsClients.entries, maxTLSClients)
}
