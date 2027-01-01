package txn

import (
	"errors"

	"golang.org/x/sys/windows"
)

// errBusy is what a rename returns while somebody uses the file.
var errBusy error = windows.ERROR_SHARING_VIOLATION

// busy reports whether a rename may work in a moment. Access is denied for
// files that are mapped into memory or being deleted.
func busy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
