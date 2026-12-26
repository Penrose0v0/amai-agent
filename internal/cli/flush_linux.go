package cli

import "golang.org/x/sys/unix"

// flushInput discards unread terminal input.
func flushInput(fd int) {
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH) // not a terminal: nothing to discard
}
