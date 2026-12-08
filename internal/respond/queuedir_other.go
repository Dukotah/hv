//go:build !windows

package respond

// secureQueueDir has nothing to add off Windows: os.MkdirAll created the
// directory 0700 and the queue writes its files 0600.
func secureQueueDir(string) error { return nil }
