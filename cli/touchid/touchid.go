// Package touchid asks the person at the Mac to confirm something, with Touch ID,
// an Apple Watch or the login password. It is a package of its own because Go
// takes no assembly (../lockwatch_darwin.s) in a package that uses cgo.
package touchid

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -Wall
#cgo LDFLAGS: -framework Foundation -framework LocalAuthentication
#include <stdlib.h>
#include "touchid.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"unsafe"
)

var (
	// ErrDeclined: the prompt was there and was not confirmed.
	ErrDeclined = errors.New("not confirmed")
	// ErrUnavailable: macOS could not show a prompt, as behind a locked screen.
	ErrUnavailable = errors.New("no way to confirm")
)

// The codes of LAError that mean that there was no prompt to answer.
var unavailable = map[C.long]bool{
	-5:    true, // no login password is set
	-6:    true, // biometry is not available, -7 not enrolled, -8 locked out
	-7:    true,
	-8:    true,
	-1004: true, // the prompt may not be shown now
}

// Ask shows the prompt and waits for the answer; nil means confirmed. macOS
// writes "opload is trying to" in front of reason. When ctx ends, the prompt is
// closed and Ask returns the cause.
func Ask(ctx context.Context, reason string) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	text := C.CString(reason)
	defer C.free(unsafe.Pointer(text))

	prompt := C.opload_prompt_new()
	defer C.opload_prompt_free(prompt)

	// Not longer than the call: the closing must not meet a freed prompt.
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		C.opload_prompt_close(prompt)
	})
	code := C.opload_prompt_ask(prompt, text)
	if !stop() {
		<-closed
	}
	switch {
	case code == 0: // also when ctx has ended since: the caller looks at it
		return nil
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case unavailable[code]:
		return fmt.Errorf("%w (LAError %d)", ErrUnavailable, int(code))
	default:
		return fmt.Errorf("%w (LAError %d)", ErrDeclined, int(code))
	}
}
