package grpc

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/pkg/logger"
)

// TransportKind selects the listener shape the config's Transport field names.
type TransportKind int

const (
	// TransportTCP is the classic host:port listener — the default, the
	// Windows transport, and the fallback for every other mode.
	TransportTCP TransportKind = iota
	// TransportUnix is a filesystem-bound Unix domain socket.
	TransportUnix
	// TransportAbstract is a Linux abstract-namespace socket. It has no
	// filesystem entry and dies with the process, which is what an
	// in-process backend on Android wants.
	TransportAbstract
)

// Transport describes the endpoint both servers (gRPC and HTTP) listen on.
type Transport struct {
	kind TransportKind
	// base is the endpoint stem: the TCP host, or the UDS path/name.
	base string
}

// ResolveTransport maps the config's Transport field to a listener shape.
// UDS shapes are honored on Linux and Android ONLY — every other platform
// (Windows, macOS, …) resolves to TCP regardless of the config, because the
// support matrix there is untested or nonexistent.
//	"unix"                  — filesystem sockets <UDSAddress>.grpc and
//	                          <UDSAddress>.http. A relative UDSAddress lands
//	                          under the app-support dir (the extension dir's
//	                          parent) so backend and frontend agree even when
//	                          the cwd differs between boots; empty derives
//	                          "miru.sock" there.
//	"abstract"              — abstract-namespace sockets "@<name>-grpc" /
//	                          "@<name>-http", where name is UDSAddress's
//	                          base name (default "miru.sock").
//
// The two protocols must NEVER share one listener: they race on Accept and
// each connection is served by whichever loop wins (observed in the spike as
// Dart HTTP clients receiving grpc-go's SETTINGS frame). The suffixes keep
// them apart.
// udsSupported reports whether this platform can serve Unix domain sockets.
// The support matrix is deliberately narrow (Linux + Android): macOS cgo
// builds are untested, Windows has no UDS at all, and every other platform
// silently keeps the classic TCP pair no matter what the config says.
func udsSupported() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "android"
}

func ResolveTransport() Transport {
	if !udsSupported() {
		return Transport{kind: TransportTCP, base: tcpHost()}
	}
	switch config.Global.Transport {
	case config.TransportUnix:
		return Transport{kind: TransportUnix, base: udsBasePath()}
	case config.TransportAbstract:
		return Transport{kind: TransportAbstract, base: abstractName()}
	default:
		if config.Global.Transport != "" {
			// A recognized-but-unknown value: keep the classic TCP pair
			// rather than inventing an endpoint the client cannot predict.
			return Transport{kind: TransportTCP, base: tcpHost()}
		}
		// An empty Transport on a UDS-capable platform defaults to the
		// abstract namespace: it auto-cleans on process death (no stale
		// socket file) and has no path-resolution coupling between the
		// frontend and the backend. The caller adds the TCP fallback on
		// top; the empty case covers a hand-written minimal config.
		return Transport{kind: TransportAbstract, base: abstractName()}
	}
}

// udsBasePath resolves the UDS endpoint stem from the config's UDSAddress.
// The FRONTEND keeps this hardcoded; the backend honors the config so a
// deployment can move the socket without a rebuild. An empty/relative
// value lands under the app-support dir (the extension dir's parent) — the
// frontend writes "" and derives the same location from its own constant.
func udsBasePath() string {
	address := config.Global.UDSAddress
	if address == "" {
		address = "miru.sock"
	}
	if filepath.IsAbs(address) {
		return address
	}
	base := config.Global.ExtensionPath
	if base == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return address
		}
		base = filepath.Join(cwd, "extensions")
	}
	return filepath.Join(filepath.Dir(base), address)
}

// abstractName derives the abstract-namespace socket name from
// UDSAddress's base name, so a path-shaped value still yields a valid
// (slash-free) abstract name.
func abstractName() string {
	address := config.Global.UDSAddress
	if address == "" {
		address = "miru.sock"
	}
	name := filepath.Base(address)
	if name == "." || name == string(filepath.Separator) {
		name = "miru.sock"
	}
	if lockedPID != 0 {
		name += "-" + strconv.Itoa(lockedPID)
	}
	return name
}

// tcpHost normalizes the configured TCP host: "tcp" (an explicit transport
// choice, not a hostname) falls back to the loopback default.
func tcpHost() string {
	address := config.Global.Address
	if address == "" || address == "tcp" {
		return "127.0.0.1"
	}
	return address
}

// Kind reports the transport shape.
func (t Transport) Kind() TransportKind { return t.kind }

// String renders the base endpoint for logs.
func (t Transport) String() string { return t.base }

// GRPCEndpoint returns the gRPC listener address for this transport. TCP
// yields host:GRPCPort; UDS shapes append the ".grpc" / "-grpc"
// discriminator.
func (t Transport) GRPCEndpoint() (string, error) {
	switch t.kind {
	case TransportAbstract:
		return "@" + t.base + "-grpc", nil
	case TransportUnix:
		return t.base + ".grpc", nil
	default:
		port := config.Global.GRPCPort
		if port == "" {
			return "", fmt.Errorf("invalid gRPCPort %q", port)
		}
		if _, err := strconv.Atoi(port); err != nil {
			return "", fmt.Errorf("invalid gRPCPort %q", port)
		}
		return t.base + ":" + port, nil
	}
}

// HTTPEndpoint returns the HTTP listener address for this transport. TCP
// yields host:Port; UDS shapes append the ".http" / "-http" discriminator.
func (t Transport) HTTPEndpoint() string {
	switch t.kind {
	case TransportAbstract:
		return "@" + t.base + "-http"
	case TransportUnix:
		return t.base + ".http"
	default:
		return t.base + ":" + config.Global.Port
	}
}

// Listen opens the endpoint. For unix sockets a stale socket file from a
// previous run is removed first and the file gets 0o660 so another process of
// the same user can connect but nothing broader can.
func (t Transport) Listen(endpoint string) (net.Listener, error) {
	if t.kind == TransportTCP {
		return net.Listen("tcp", endpoint)
	}
	// An abstract-namespace socket keeps its "@" in the ADDRESS: Go's
	// net.Listen("unix", "@name") strips it and binds the abstract entry, so
	// the endpoint string we log/store stays dialable as-is (grpc-go's
	// "unix:@name" target, grpc-dart's InternetAddress("@name", unix)).
	name := endpoint
	if t.kind == TransportUnix {
		if fi, err := os.Stat(name); err == nil && fi.Mode()&os.ModeSocket != 0 {
			// Only a dead socket is stale: another core may be serving it.
			if conn, err := net.Dial("unix", name); err == nil {
				conn.Close()
				return nil, fmt.Errorf("socket %s is in use by another core", name)
			}
			if err := os.Remove(name); err != nil {
				return nil, fmt.Errorf("remove stale socket %s: %w", name, err)
			}
		}
	}
	lis, err := net.Listen("unix", name)
	if err != nil {
		return nil, err
	}
	if t.kind == TransportAbstract && lockedPID != 0 {
		return pidListener{Listener: lis, pid: lockedPID}, nil
	}
	if t.kind == TransportUnix {
		if err := os.Chmod(name, 0o660); err != nil {
			logger.Printf("chmod %s: %v", name, err)
		}
	}
	return lis, nil
}

// Name renders the transport kind for logs.
func Name(k TransportKind) string {
	switch k {
	case TransportUnix:
		return "unix"
	case TransportAbstract:
		return "abstract"
	default:
		return "tcp"
	}
}
