//go:build !unix

package testutil

import "os"

// No file locking here: tests that use go2rtc's port may collide when
// packages run in parallel. Use go test -p 1 on these platforms.
func lockFile(*os.File) error   { return nil }
func unlockFile(*os.File) error { return nil }
