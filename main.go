package main

import (
	"flag"
	"os"
	"path/filepath"
	"sync"

	"github.com/miru-project/miru-core/binary"
	"github.com/miru-project/miru-core/pkg/grpc"
)

import "C"

// main is the CLI entry point.
//
// In a `-buildmode=c-shared` build Go renames main() to
// `_cgo_wait_runtime_init_done` and RUNS IT when the shared library is
// loaded, before any caller can invoke the exported functions. That load-time
// run has no command line, so `flag.Parse()` yields an EMPTY config path and
// the core tried to create its configuration file at "" — a panic that killed
// every process that merely loaded the library (the Widgetbook catalog, which
// boots no core isolate at all).
//
// The load-time run must therefore not boot the core: a library consumer
// boots it explicitly through [initDyLib], with the config path it owns.
// The CLI still boots it, with the path from the command line.
func main() {
	configPath := flag.String("config", "config.json", "Path to configuration file")
	flag.Parse()

	// A library load has no arguments, so the flag keeps its default. Only
	// the CLI (where the flag was actually parsed) boots the core here.
	if len(os.Args) > 1 {
		binary.InitProgram(configPath)
	}
}

// bootOnce keeps one core per process. On Android the Flutter engine can be
// recreated while the process, and the core in it, keeps running.
var bootOnce sync.Once

//export initDyLib
func initDyLib(configPath *C.char) {
	configPathStr := C.GoString(configPath)
	if configPathStr == "" {
		// A library consumer that has not resolved a config path yet (the
		// Widgetbook catalog boots no core) must not bring the core up with
		// an empty path: the core would try to create its configuration
		// file at "" and panic.
		return
	}
	// The config path names a FILE, so its directory is the log directory
	// the core opens.
	if dir := filepath.Dir(configPathStr); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	bootOnce.Do(func() {
		// The app and the core share this process.
		grpc.LockToPID(os.Getpid())
		go binary.InitProgram(&configPathStr)
	})
}
