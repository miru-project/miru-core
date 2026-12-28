package logger

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const crashFileName = "miru_core_crash.log"

// crashFile receives dedicated, identifiable crash entries so the Flutter
// client can export miru_core crashes without scraping the runtime log.
var (
	crashMu   sync.Mutex
	crashFile *cappedFile
)

// InitLog sends the standard logger, and with it every log call of the core,
// to miru_core.log. An unwritable folder leaves stderr only.
func InitLog(logFolder string) {
	w := &lineWriter{}
	file, err := openCapped(filepath.Join(logFolder, "miru_core.log"))
	if err == nil {
		w.out = append(w.out, file)
	}
	if stderrIsRead() {
		w.out = append(w.out, os.Stderr)
	}
	log.SetFlags(0) // lineWriter adds the time
	log.SetOutput(w)
	if err != nil {
		log.Println("Failed to open log file:", err)
	}
	log.Println("Miru Core starting")

	if cf, err := openCapped(filepath.Join(logFolder, crashFileName)); err == nil {
		crashMu.Lock()
		crashFile = cf
		crashMu.Unlock()
	}
}

// stderrIsRead is false for /dev/null, the stderr of Android apps
func stderrIsRead() bool {
	st, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, null)
}

// LogCrash writes a crash entry to the crash log and stderr. Before InitLog
// the crash log is in the working directory, so early startup crashes are
// persisted too.
func LogCrash(s string) {
	entry := append(redact([]byte(s)), '\n')
	crashMu.Lock()
	if crashFile == nil {
		if cf, err := openCapped(crashFileName); err == nil {
			crashFile = cf
		}
	}
	if crashFile != nil {
		_, _ = crashFile.Write(entry)
	}
	crashMu.Unlock()
	_, _ = os.Stderr.Write(entry)
	if log.Writer() != io.Writer(os.Stderr) {
		log.Println("crash recorded in", crashFileName)
	}
}

func Printf(format string, v ...any) { log.Printf(format, v...) }
func Println(v ...any)               { log.Println(v...) }
func Print(v ...any)                 { log.Print(v...) }
func Fatalf(format string, v ...any) { log.Fatal(fmt.Sprintf(format, v...)) }
func Fatalln(v ...any)               { log.Fatalln(v...) }
func Fatal(v ...any)                 { log.Fatal(v...) }
