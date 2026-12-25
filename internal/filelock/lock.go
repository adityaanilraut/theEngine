// Package filelock coordinates writers across independent theEngine processes.
package filelock

import "errors"

var ErrBusy = errors.New("file is already locked for writing")
