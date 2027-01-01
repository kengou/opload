// Package responsible asks macOS which process another one belongs to: the app or
// program that the privacy settings count it as. A process inherits that from its
// parent and keeps it when the parent ends. It is a package of its own because Go
// takes no assembly (../lockwatch_darwin.s) in a package that uses cgo.
package responsible

/*
#include <dlfcn.h>
#include <sys/types.h>

// In no header, so it is looked up: a macOS without it gives no answer.
static pid_t opload_responsible(pid_t pid) {
	pid_t (*ask)(pid_t) = (pid_t (*)(pid_t))dlsym(RTLD_DEFAULT, "responsibility_get_pid_responsible_for_pid");
	return ask ? ask(pid) : -1;
}
*/
import "C"

// PID returns the process that pid belongs to. That is pid itself when it belongs
// to no other or the other one has ended, and below 1 when macOS does not say.
func PID(pid int) int {
	return int(C.opload_responsible(C.pid_t(pid)))
}
