//go:build unix

package txn

import (
	"errors"
	"syscall"
)

// errBusy is what a rename returns while somebody uses the file.
var errBusy error = syscall.ETXTBSY

// busy reports whether a rename may work in a moment.
func busy(err error) bool { return errors.Is(err, syscall.ETXTBSY) }
