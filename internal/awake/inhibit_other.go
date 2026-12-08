//go:build !windows && !linux && !darwin

package awake

import "runtime"

// newInhibitor has nothing to offer on this platform, and says so rather than
// no-opping: `hv status` must never show a hold hv does not have.
func newInhibitor(cfg Config) Inhibitor { return Unsupported("none (" + runtime.GOOS + ")") }
