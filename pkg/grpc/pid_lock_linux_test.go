package grpc

import (
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// TestMain doubles as the "other process": with MIRU_TEST_DIAL set it only
// dials that socket and exits 0 when it was served.
func TestMain(m *testing.M) {
	if addr := os.Getenv("MIRU_TEST_DIAL"); addr != "" {
		if served(addr) {
			os.Exit(0)
		}
		os.Exit(3)
	}
	os.Exit(m.Run())
}

func served(addr string) bool {
	conn, err := net.Dial("unix", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	b, _ := io.ReadAll(conn)
	return string(b) == "ok"
}

func TestAbstractSocketServesOnlyLockedPID(t *testing.T) {
	LockToPID(os.Getpid())
	t.Cleanup(func() { LockToPID(0) })
	withConfig(t, "abstract", "127.0.0.1", "miru-test.sock", "/tmp/ext", "3000", "3001")

	tr := ResolveTransport()
	addr, _ := tr.GRPCEndpoint()
	if want := "@miru-test.sock-" + strconv.Itoa(os.Getpid()) + "-grpc"; addr != want {
		t.Fatalf("endpoint = %q, want %q", addr, want)
	}
	lis, err := tr.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "ok")
			conn.Close()
		}
	}()

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "MIRU_TEST_DIAL="+addr)
	err = cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 3 {
		t.Errorf("another process: err = %v, want it refused (exit 3)", err)
	}
	if !served(addr) {
		t.Error("the locked process itself was refused")
	}
}
