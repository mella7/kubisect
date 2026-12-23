//go:build !linux && !darwin

package sandbox

// lock does nothing where file locks are not available.
func lock(string) (unlock func(), err error) { return func() {}, nil }
