package types

import "errors"

// ErrVolumesNotKept refuses an uninstall that was asked to keep the volumes, but
// can't, or can't tell.
var ErrVolumesNotKept = errors.New("this command deleted nothing")

// ErrVolumesNeeded refuses an uninstall that would delete volumes that services
// outside the release need.
var ErrVolumesNeeded = errors.New("other services need volumes of this release, so nothing was deleted")
