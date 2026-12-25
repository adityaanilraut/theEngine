//go:build windows

package session

// Windows does not support FlushFileBuffers on directory handles.
func syncDir(string) error { return nil }
