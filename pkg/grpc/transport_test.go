package grpc

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miru-project/miru-core/config"
)

// withConfig swaps the global config for the test and restores it after.
func withConfig(t *testing.T, transport, address, udsAddress, extPath, port, grpcPort string) {
	t.Helper()
	old := config.Global
	config.Global.Transport = transport
	config.Global.Address = address
	config.Global.UDSAddress = udsAddress
	config.Global.ExtensionPath = extPath
	config.Global.Port = port
	config.Global.GRPCPort = grpcPort
	t.Cleanup(func() { config.Global = old })
}

// An explicit "tcp" resolves exactly as before the transport field existed.
// The EMPTY transport is covered by TestResolveTransportEmptyDefaultsAbstract:
// on Linux/Android it now defaults to the abstract namespace the client prioritizes.
func TestResolveTransportTCPDefaults(t *testing.T) {
	for _, tc := range []struct{ transport, address, wantHost string }{
		{"tcp", "127.0.0.1", "127.0.0.1"},
		{"tcp", "", "127.0.0.1"},
		{"tcp", "tcp", "127.0.0.1"},
	} {
		withConfig(t, tc.transport, tc.address, "", "/tmp/ext", "3000", "3001")
		tr := ResolveTransport()
		if tr.Kind() != TransportTCP {
			t.Errorf("transport %q address %q: kind = %v, want tcp", tc.transport, tc.address, tr.Kind())
		}
		ep, err := tr.GRPCEndpoint()
		if err != nil {
			t.Fatalf("transport %q: GRPCEndpoint: %v", tc.transport, err)
		}
		if want := tc.wantHost + ":3001"; ep != want {
			t.Errorf("transport %q: gRPC endpoint = %q, want %q", tc.transport, ep, want)
		}
		if got := tr.HTTPEndpoint(); got != tc.wantHost+":3000" {
			t.Errorf("transport %q: HTTP endpoint = %q, want %q", tc.transport, got, tc.wantHost+":3000")
		}
	}
}

// An unknown transport value keeps the classic TCP pair (never invent an
// endpoint the client cannot predict).
func TestResolveTransportUnknownFallsBackTCP(t *testing.T) {
	withConfig(t, "junk", "0.0.0.0", "", "/tmp/ext", "3000", "3001")
	tr := ResolveTransport()
	if tr.Kind() != TransportTCP {
		t.Errorf("unknown transport: kind = %v, want tcp", tr.Kind())
	}
}

// An empty transport on a UDS-capable platform defaults to the abstract
// namespace: auto-clean on process death, no path-resolution coupling. A
// minimal hand-written config boots with sockets without carrying
// transport keys.
func TestResolveTransportEmptyDefaultsAbstract(t *testing.T) {
	withConfig(t, "", "127.0.0.1", "", "/tmp/ext", "3000", "3001")
	tr := ResolveTransport()
	if tr.Kind() != TransportAbstract {
		t.Fatalf("empty transport: kind = %v, want abstract", tr.Kind())
	}
	if ep, _ := tr.GRPCEndpoint(); ep != "@miru.sock-grpc" {
		t.Errorf("gRPC endpoint = %q, want @miru.sock-grpc", ep)
	}
}

func TestResolveTransportAbstract(t *testing.T) {
	withConfig(t, "abstract", "127.0.0.1", "miru.sock", "/tmp/ext", "3000", "3001")
	tr := ResolveTransport()
	if tr.Kind() != TransportAbstract {
		t.Fatalf("kind = %v, want abstract", tr.Kind())
	}
	if ep, _ := tr.GRPCEndpoint(); ep != "@miru.sock-grpc" {
		t.Errorf("gRPC endpoint = %q, want @miru.sock-grpc", ep)
	}
	if ep := tr.HTTPEndpoint(); ep != "@miru.sock-http" {
		t.Errorf("HTTP endpoint = %q, want @miru.sock-http", ep)
	}
}

// An abstract name must never carry a slash: a path-shaped UDSAddress
// contributes only its base name.
func TestResolveTransportAbstractFromPath(t *testing.T) {
	withConfig(t, "abstract", "127.0.0.1", "/data/app/support/miru.sock", "/tmp/ext", "3000", "3001")
	if ep, _ := ResolveTransport().GRPCEndpoint(); ep != "@miru.sock-grpc" {
		t.Errorf("gRPC endpoint = %q, want @miru.sock-grpc", ep)
	}
}

func TestResolveTransportUnixPathRelative(t *testing.T) {
	// Relative UDSAddresses resolve under the app-support dir (the extension
	// dir's parent) so the backend and the frontend agree regardless of cwd.
	withConfig(t, "unix", "127.0.0.1", "miru.sock", "/data/app/support/extensions", "3000", "3001")
	tr := ResolveTransport()
	if tr.Kind() != TransportUnix {
		t.Fatalf("kind = %v, want unix", tr.Kind())
	}
	want := filepath.Join("/data/app/support", "miru.sock.grpc")
	if ep, _ := tr.GRPCEndpoint(); ep != want {
		t.Errorf("gRPC endpoint = %q, want %q", ep, want)
	}
}

// An empty UDSAddress derives "miru.sock" in the app-support dir.
func TestResolveTransportUnixDefaultPath(t *testing.T) {
	withConfig(t, "unix", "127.0.0.1", "", "/data/app/support/extensions", "3000", "3001")
	ep, _ := ResolveTransport().GRPCEndpoint()
	want := filepath.Join("/data/app/support", "miru.sock.grpc")
	if ep != want {
		t.Errorf("gRPC endpoint = %q, want %q", ep, want)
	}
}

func TestListenUnixStaleSocketRemoved(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "t.sock")
	// A DEAD socket file (no listener) must be removed, not fatal: a previous
	// run that crashed without cleanup would otherwise block every boot.
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("pre-listen: %v", err)
	}
	lis.Close()

	tr := Transport{kind: TransportUnix, base: sock}
	lis2, err := tr.Listen(sock)
	if err != nil {
		t.Fatalf("listen over stale socket: %v", err)
	}
	defer lis2.Close()

	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat after listen: %v", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("socket file mode %v, want a socket", fi.Mode())
	}
	if fi.Mode().Perm() != 0o660 {
		t.Errorf("socket perms = %v, want 0660", fi.Mode().Perm())
	}

	// A client can connect through the fresh listener.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Close()
}

func TestListenUnixKeepsLiveSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "t.sock")
	tr := Transport{kind: TransportUnix, base: sock}
	first, err := tr.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := tr.Listen(sock); err == nil {
		second.Close()
		t.Fatal("a second core took over a socket that is in use")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("the first core lost its socket: %v", err)
	}
	conn.Close()
}

func TestListenOpensAbstractThenFileThenTCP(t *testing.T) {
	dir := t.TempDir()
	withConfig(t, "abstract", "127.0.0.1", "miru-order.sock", filepath.Join(dir, "extensions"), "0", "0")
	kinds := func(listeners []net.Listener) (got []string) {
		for _, l := range listeners {
			got = append(got, l.Addr().Network()+":"+l.Addr().String())
			l.Close()
		}
		return got
	}
	got := kinds(ListenGRPC())
	if len(got) != 3 || got[0] != "unix:@miru-order.sock-grpc" ||
		got[1] != "unix:"+filepath.Join(dir, "miru-order.sock.grpc") ||
		!strings.HasPrefix(got[2], "tcp:127.0.0.1:") {
		t.Errorf("gRPC endpoints = %v, want abstract, file, tcp", got)
	}

	// One taken endpoint must not cost the others.
	held, err := net.Listen("unix", "@miru-order.sock-http")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if got := kinds(ListenHTTP()); len(got) != 2 {
		t.Errorf("HTTP endpoints with abstract taken = %v, want file and tcp", got)
	}
}

func TestListenTCPStillWorks(t *testing.T) {
	tr := Transport{kind: TransportTCP, base: "127.0.0.1"}
	lis, err := tr.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	lis.Close()
}
