// Package testutil holds helpers shared by tests in several packages.
package testutil

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// LockGo2RTCPort serializes tests that start go2rtc through
// go2rtcmgr.Manager, which always uses go2rtc's fixed API port 1984 (and
// binds it briefly in its pre-flight check). go test runs each package's
// tests in a separate process, in parallel, so without this a test in one
// package holding the port fails a test in another. The lock is a file
// lock, so it works across those processes. It is released after the test
// once the port is free again.
func LockGo2RTCPort(t testing.TB) {
	t.Helper()
	path := filepath.Join(os.TempDir(), "wyze-bridge-test-go2rtc-port.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open port lock: %v", err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		t.Fatalf("take port lock: %v", err)
	}
	t.Cleanup(func() {
		waitPortFree("127.0.0.1:1984", 5*time.Second)
		_ = unlockFile(f)
		f.Close()
	})
}

// waitPortFree waits for a killed child process to let go of addr, so the
// next test's pre-flight check doesn't see it in use.
func waitPortFree(addr string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ln, err := net.Listen("tcp", addr); err == nil {
			ln.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
