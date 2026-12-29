package cli

import "golang.org/x/sys/unix"

// flushInput discards unread terminal input.
func flushInput(fd int) {
	_ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 1) // FREAD; not a terminal: nothing to discard
}
