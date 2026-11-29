//go:build !unix

package recoverybundle

// statDevice says nothing where the system has no Unix device numbers, so
// checkOutDir's mount-point check does not refuse there; the rename then
// fails on a mount point instead, after the tree was written beside it.
func statDevice(string) (uint64, bool) { return 0, false }
