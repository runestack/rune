package types

import "errors"

// ErrVolumesNotKept refuses an uninstall that was asked to keep the volumes, but
// can't, or can't tell.
var ErrVolumesNotKept = errors.New("this command deleted nothing")
