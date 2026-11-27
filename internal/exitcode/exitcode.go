// Package exitcode defines the process exit codes of internxt-offsite.
package exitcode

import "errors"

const (
	OK        = 0
	Fail      = 1  // generic error
	Usage     = 2  // usage or config invalid
	Partial   = 3  // some sets failed
	Transport = 10 // network, 429 or 5xx after retries
	Locked    = 11 // another run or stale exclusive lock
	Quota     = 12 // quota gate refused
	Tripwire  = 13 // deletes blocked
	Auth      = 14 // login rejected (401: rclone config reconnect inxt:) or no rclone access in the plan (402)
)

// Error carries the exit code an error should end the process with.
type Error struct {
	Code int
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Code returns the exit code for err: OK for nil, Fail unless err wraps an *Error.
func Code(err error) int {
	if err == nil {
		return OK
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Fail
}
