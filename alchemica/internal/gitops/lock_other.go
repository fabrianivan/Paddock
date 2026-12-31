//go:build !unix

package gitops

import "context"

// lockFile: without flock (Windows) one process runs the jobs, and the in-process lock suffices.
func lockFile(context.Context, string) (func(), error) { return func() {}, nil }
