//go:build !unix

package analytics

// lockDir is a no-op where there is no flock: those platforms run no update overlap, so the
// in-process mutex is the only order the spool needs.
func lockDir(string) (func(), error) { return func() {}, nil }
