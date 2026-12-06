package memql

import "time"

// SetCallsWorkerRecheckForTest shortens the open-stream re-check (callsWorkerRecheck and its
// retry) so a test that drives the real resolver does not wait seconds. It returns the function
// that restores the production values. Test code only.
func SetCallsWorkerRecheckForTest(interval, retry time.Duration) (restore func()) {
	oldInterval, oldRetry := callsWorkerRecheck.Load(), callsWorkerRetry.Load()
	callsWorkerRecheck.Store(int64(interval))
	callsWorkerRetry.Store(int64(retry))
	return func() { callsWorkerRecheck.Store(oldInterval); callsWorkerRetry.Store(oldRetry) }
}
