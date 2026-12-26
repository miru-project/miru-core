package torrent

import (
	"net"
	"testing"
)

// Another Miru app holding the torrent port must not stop this one: the
// failure used to exit the whole process.
func TestNewClientUsesFreePortWhenTaken(t *testing.T) {
	old := DataDir
	DataDir = t.TempDir()
	t.Cleanup(func() { DataDir = old })

	held, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port

	client, err := newClient(port)
	if err != nil {
		t.Fatalf("newClient with port %d taken: %v", port, err)
	}
	defer client.Close()
	if got := client.LocalPort(); got == port || got == 0 {
		t.Errorf("LocalPort = %d, want a free port other than %d", got, port)
	}
}
