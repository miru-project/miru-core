package network

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ip(s string) net.IPAddr { return net.IPAddr{IP: net.ParseIP(s)} }

func newTestDNS(lookup func(host string) ([]net.IPAddr, error)) *dnsCache {
	return &dnsCache{
		hosts:  make(map[string]*dnsEntry),
		lookup: func(_ context.Context, host string) ([]net.IPAddr, error) { return lookup(host) },
	}
}

// useDNS swaps the shared cache.
func useDNS(t *testing.T, c *dnsCache) {
	old := *dns.swap(c)
	t.Cleanup(func() { dns.swap(&old) })
}

func (c *dnsCache) swap(with *dnsCache) *dnsCache {
	c.Lock()
	defer c.Unlock()
	old := &dnsCache{hosts: c.hosts, lookup: c.lookup}
	c.hosts, c.lookup = with.hosts, with.lookup
	return old
}

func (c *dnsCache) age(host string, by time.Duration) {
	c.Lock()
	defer c.Unlock()
	c.hosts[host].at = time.Now().Add(-by)
}

func TestDNSCacheSharesOneLookup(t *testing.T) {
	var lookups atomic.Int32
	release := make(chan struct{})
	c := newTestDNS(func(string) ([]net.IPAddr, error) {
		lookups.Add(1)
		<-release
		return []net.IPAddr{ip("192.0.2.1")}, nil
	})
	// the first caller gives up: the others still get the answer
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan error)
	go func() {
		_, err := c.LookupIPAddr(ctx, "a.example")
		gaveUp <- err
	}()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			addrs, err := c.LookupIPAddr(context.Background(), "a.example")
			assert.NoError(t, err)
			assert.Len(t, addrs, 1)
		})
	}
	cancel()
	assert.ErrorIs(t, <-gaveUp, context.Canceled)
	close(release)
	wg.Wait()
	assert.EqualValues(t, 1, lookups.Load())
}

func TestDNSCacheAges(t *testing.T) {
	var lookups atomic.Int32
	c := newTestDNS(func(string) ([]net.IPAddr, error) {
		if lookups.Add(1) == 1 {
			return []net.IPAddr{ip("192.0.2.1")}, nil
		}
		return []net.IPAddr{ip("192.0.2.2")}, nil
	})
	get := func() string {
		addrs, err := c.LookupIPAddr(context.Background(), "a.example")
		require.NoError(t, err)
		return addrs[0].String()
	}
	assert.Equal(t, "192.0.2.1", get())
	assert.Equal(t, "192.0.2.1", get())
	assert.EqualValues(t, 1, lookups.Load())

	c.age("a.example", dnsFresh)
	assert.Equal(t, "192.0.2.1", get(), "outdated: answers at once")
	assert.Eventually(t, func() bool { return get() == "192.0.2.2" }, time.Second, time.Millisecond)
	assert.EqualValues(t, 2, lookups.Load())

	c.drop("a.example")
	get()
	assert.EqualValues(t, 3, lookups.Load())
}

func TestDNSCacheKeepsNoError(t *testing.T) {
	fail := true
	c := newTestDNS(func(string) ([]net.IPAddr, error) {
		if fail {
			return nil, errors.New("offline")
		}
		return []net.IPAddr{ip("192.0.2.1")}, nil
	})
	_, err := c.LookupIPAddr(context.Background(), "a.example")
	require.EqualError(t, err, "offline")
	fail = false
	_, err = c.LookupIPAddr(context.Background(), "a.example")
	require.NoError(t, err)
}

func TestDNSCacheIsBounded(t *testing.T) {
	c := newTestDNS(func(string) ([]net.IPAddr, error) { return []net.IPAddr{ip("192.0.2.1")}, nil })
	for i := range dnsMaxSize + 50 {
		_, err := c.LookupIPAddr(context.Background(), time.Duration(i).String())
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, len(c.hosts), dnsMaxSize)
}

// An IPv6 that leads nowhere must not hold up a host that also has IPv4, and a
// host that moved is looked up again.
func TestCachedDialer(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	moved := false
	useDNS(t, newTestDNS(func(host string) ([]net.IPAddr, error) {
		if host == "moved.example" && !moved {
			return []net.IPAddr{ip("127.0.0.9")}, nil
		}
		return []net.IPAddr{ip("100::1"), ip("127.0.0.1")}, nil
	}))

	start := time.Now()
	conn, err := cachedDialer{}.Dial("tcp", "both.example:"+port)
	require.NoError(t, err)
	conn.Close()
	assert.Less(t, time.Since(start), 2*time.Second)

	_, err = cachedDialer{}.Dial("tcp", "moved.example:"+port)
	require.Error(t, err)
	moved = true
	conn, err = cachedDialer{}.Dial("tcp", "moved.example:"+port)
	require.NoError(t, err)
	conn.Close()
}

func TestLookupHedged(t *testing.T) {
	answer := func(after time.Duration, addr string) lookupFunc {
		return func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			select {
			case <-time.After(after):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if addr == "" {
				return nil, errors.New("not found")
			}
			return []net.IPAddr{ip(addr)}, nil
		}
	}
	const system, backup = "192.0.2.1", "192.0.2.2"
	var asked atomic.Int32
	firstLost := func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if asked.Add(1) == 1 {
			return answer(5*time.Second, backup)(ctx, host)
		}
		return answer(0, backup)(ctx, host)
	}
	for name, c := range map[string]struct {
		system, backup lookupFunc
		want           string
	}{
		"system in time":           {answer(0, system), answer(0, backup), system},
		"system in time, no name":  {answer(0, ""), answer(0, backup), ""},
		"system stalls":            {answer(5*time.Second, system), answer(0, backup), backup},
		"both lose a reply":        {answer(5*time.Second, system), firstLost, backup},
		"slow, backup has nothing": {answer(time.Second, system), answer(0, ""), system},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			addrs, err := lookupHedged(context.Background(), "a.example", c.system, c.backup)
			assert.Less(t, time.Since(start), 2*time.Second)
			if c.want == "" {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, addrs[0].String())
		})
	}
}
