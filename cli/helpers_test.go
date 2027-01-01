package main

import (
	"testing"
	"time"
)

// stubNow pins nowFunc for the duration of a test.
func stubNow(t *testing.T, now time.Time) {
	t.Helper()
	old := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = old })
}
