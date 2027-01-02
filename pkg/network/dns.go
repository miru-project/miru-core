package network

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

const (
	dnsFresh   = 5 * time.Minute  // used as is
	dnsStale   = time.Hour        // still used, refreshed behind
	dnsTimeout = 15 * time.Second // one lookup
	dnsMaxSize = 512

	// the system resolver's head start
	dnsHedgeDelay = 300 * time.Millisecond
	dnsHedges     = 4

	dialTimeout = 15 * time.Second
	// head start of the address family the system prefers (RFC 8305)
	dialFallbackDelay = 300 * time.Millisecond
)

// dns is the one cache behind every transport.
var dns = &dnsCache{
	hosts: make(map[string]*dnsEntry),
	lookup: func(ctx context.Context, host string) ([]net.IPAddr, error) {
		// by call: Init may replace the default resolver
		return lookupHedged(ctx, host, net.DefaultResolver.LookupIPAddr, goResolver.LookupIPAddr)
	},
}

// goResolver asks the system's DNS servers itself. Where it cannot read them
// (Android, no resolv.conf) it fails, which changes nothing.
var goResolver = &net.Resolver{PreferGo: true}

type lookupFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

// lookupHedged asks system, and backup beside it once system is slow, again each
// second: both wait 5 s when a reply gets lost. System has the last word, it
// knows the names of a VPN or the local network: backup only ever counts with
// an address, never with an error.
func lookupHedged(ctx context.Context, host string, system, backup lookupFunc) ([]net.IPAddr, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		addrs []net.IPAddr
		err   error
	}
	ask := func(lookup lookupFunc, to chan<- result) {
		addrs, err := lookup(ctx, host)
		to <- result{addrs, err}
	}
	// room for every answer: the late ones have no reader
	fromSystem, fromBackup := make(chan result, 1), make(chan result, dnsHedges)
	go ask(system, fromSystem)
	timer := time.NewTimer(dnsHedgeDelay)
	defer timer.Stop()
	for asked := 0; ; {
		select {
		case r := <-fromSystem:
			return r.addrs, r.err
		case r := <-fromBackup:
			if r.err == nil && len(r.addrs) > 0 {
				return r.addrs, nil
			}
		case <-timer.C:
			go ask(backup, fromBackup)
			if asked++; asked < dnsHedges {
				timer.Reset(time.Second)
			}
		}
	}
}

type dnsEntry struct {
	addrs []net.IPAddr // last good answer
	at    time.Time
	err   error
	// closed when the running lookup ends, nil when none runs
	running chan struct{}
}

// dnsCache keeps the addresses of hosts. Callers asking for the same host share
// one lookup. It is a fasthttp.Resolver.
type dnsCache struct {
	sync.Mutex
	hosts  map[string]*dnsEntry
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func (c *dnsCache) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IPAddr{{IP: ip}}, nil
	}
	c.Lock()
	e := c.hosts[host]
	if e == nil {
		c.trim()
		e = &dnsEntry{}
		c.hosts[host] = e
	}
	age := time.Since(e.at)
	if age >= dnsFresh && e.running == nil {
		e.running = make(chan struct{})
		go c.refresh(host, e)
	}
	if e.addrs != nil && age < dnsStale {
		defer c.Unlock()
		return e.addrs, nil
	}
	running := e.running
	c.Unlock()

	select {
	case <-running:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.Lock()
	defer c.Unlock()
	if e.err != nil {
		return nil, e.err
	}
	return e.addrs, nil
}

// refresh belongs to no caller: one that gives up must not fail the others.
func (c *dnsCache) refresh(host string, e *dnsEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), dnsTimeout)
	defer cancel()
	addrs, err := c.lookup(ctx, host)
	if err == nil && len(addrs) == 0 {
		err = &net.DNSError{Err: "no address", Name: host, IsNotFound: true}
	}
	c.Lock()
	defer c.Unlock()
	if e.err = err; err == nil {
		e.addrs, e.at = addrs, time.Now()
	}
	close(e.running)
	e.running = nil
}

// drop forgets a host none of whose addresses answered.
func (c *dnsCache) drop(host string) {
	c.Lock()
	defer c.Unlock()
	delete(c.hosts, host)
}

// trim makes room: outdated hosts first, any if that is not enough.
func (c *dnsCache) trim() {
	for _, outdated := range []bool{true, false} {
		for host, e := range c.hosts {
			if len(c.hosts) < dnsMaxSize {
				return
			}
			if e.running == nil && (!outdated || time.Since(e.at) >= dnsFresh) {
				delete(c.hosts, host)
			}
		}
	}
}

// cachedDialer dials like net.Dialer, with the addresses from [dns].
type cachedDialer struct{}

func (d cachedDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (cachedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := dns.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var first, second []string
	var firstIs4 bool
	for _, ip := range ips {
		is4 := ip.IP.To4() != nil
		if (network == "tcp4" && !is4) || (network == "tcp6" && is4) {
			continue
		}
		target := net.JoinHostPort(ip.String(), port)
		if len(first) == 0 {
			firstIs4 = is4
		}
		if is4 == firstIs4 {
			first = append(first, target)
		} else {
			second = append(second, target)
		}
	}
	if len(first) == 0 {
		return nil, &net.DNSError{Err: "no suitable address", Name: host, IsNotFound: true}
	}
	conn, err := dialRace(ctx, network, first, second)
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		dns.drop(host)
	}
	return conn, err
}

// dialRace tries first, and second beside it once first failed or is slow.
func dialRace(ctx context.Context, network string, first, second []string) (net.Conn, error) {
	if len(second) == 0 {
		return dialSerial(ctx, network, first)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, 2)
	try := func(addrs []string) {
		conn, err := dialSerial(ctx, network, addrs)
		results <- result{conn, err}
	}
	go try(first)
	timer := time.NewTimer(dialFallbackDelay)
	defer timer.Stop()

	running, started := 1, false
	var firstErr error
	for {
		select {
		case <-timer.C:
		case r := <-results:
			running--
			if r.err == nil {
				if running > 0 {
					go func() { // the loser may still connect
						if late := <-results; late.conn != nil {
							late.conn.Close()
						}
					}()
				}
				return r.conn, nil
			}
			if firstErr == nil {
				firstErr = r.err
			}
			if started && running == 0 {
				return nil, firstErr
			}
		}
		if !started {
			started = true
			running++
			go try(second)
		}
	}
}

// dialSerial tries the addresses in turn, each with its share of the time left.
func dialSerial(ctx context.Context, network string, addrs []string) (net.Conn, error) {
	dialer := net.Dialer{
		// a connection is kept and reused: notice a dead one in half a minute
		KeepAliveConfig: net.KeepAliveConfig{
			Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3,
		},
	}
	var firstErr error
	for i, addr := range addrs {
		if deadline, ok := ctx.Deadline(); ok {
			share := time.Until(deadline) / time.Duration(len(addrs)-i)
			dialer.Timeout = max(share, 2*time.Second)
		}
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, firstErr
}
