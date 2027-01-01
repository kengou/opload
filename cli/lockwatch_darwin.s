#include "textflag.h"

// Jumps into libSystem, and their addresses for the calls in
// lockwatch_darwin.go.

TEXT notifyRegisterFD<>(SB),NOSPLIT,$0-0
	JMP	libc_notify_register_file_descriptor(SB)
GLOBL	·notifyRegisterFDAddr(SB), RODATA, $8
DATA	·notifyRegisterFDAddr(SB)/8, $notifyRegisterFD<>(SB)

TEXT notifyGetState<>(SB),NOSPLIT,$0-0
	JMP	libc_notify_get_state(SB)
GLOBL	·notifyGetStateAddr(SB), RODATA, $8
DATA	·notifyGetStateAddr(SB)/8, $notifyGetState<>(SB)

TEXT notifyCancel<>(SB),NOSPLIT,$0-0
	JMP	libc_notify_cancel(SB)
GLOBL	·notifyCancelAddr(SB), RODATA, $8
DATA	·notifyCancelAddr(SB)/8, $notifyCancel<>(SB)

TEXT clockNsec<>(SB),NOSPLIT,$0-0
	JMP	libc_clock_gettime_nsec_np(SB)
GLOBL	·clockNsecAddr(SB), RODATA, $8
DATA	·clockNsecAddr(SB)/8, $clockNsec<>(SB)
