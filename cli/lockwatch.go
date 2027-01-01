// lockwatch.go — two facts read from the system: is the screen locked, and how
// long the machine has slept since boot. lockwatch_darwin.go reads them.
package main

// lockWatch is one registration for screen-lock events. locked reports the
// current state; an error means it cannot be read.
type lockWatch struct {
	locked func() (bool, error)
	close  func()
}

// openLockWatch registers. onLock runs for each posted event; onEnd runs once
// if the watch stops for any reason other than close or ctx.
var openLockWatch = defaultOpenLockWatch

// sleptTotal is how long the machine has been asleep since boot.
var sleptTotal = defaultSleptTotal
