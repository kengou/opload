package main

// Values of callerInfo.Trace.
const (
	traceTraced      = "traced"
	tracePartly      = "partly"
	traceUntraceable = "untraceable"
)

// callerInfo is what the kernel says about a socket peer. PID is 0 when the
// peer could not be read.
//
// It is attribution for the audit log and the display only. Any program of the
// same user can choose its name and its parent, so nothing may ever be allowed
// or refused because of a label.
type callerInfo struct {
	PID, PPID                  int
	Actor, Via, Context, Trace string
}

const maxLabelLen = 64

// cleanLabel makes a process-chosen name safe to log and to print: printable,
// cut to maxLabelLen characters.
func cleanLabel(s string) string {
	s = printable(s)
	if runes := []rune(s); len(runes) > maxLabelLen {
		return string(runes[:maxLabelLen])
	}
	return s
}
