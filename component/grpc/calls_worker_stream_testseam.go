package memql

import "time"

// SetCallsWorkerRecheckForTest shortens the open-stream re-check (callsWorkerRecheck and its
// retry) so a test that drives the real resolver does not wait seconds. It returns the function
// that restores the production values. Test code only.
func SetCallsWorkerRecheckForTest(interval, retry time.Duration) (restore func()) {
	oldInterval, oldRetry := callsWorkerRecheck, callsWorkerRetry
	callsWorkerRecheck, callsWorkerRetry = interval, retry
	return func() { callsWorkerRecheck, callsWorkerRetry = oldInterval, oldRetry }
}
