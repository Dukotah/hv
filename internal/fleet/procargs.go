package fleet

import (
	"bytes"
	"encoding/binary"
)

// This file holds the pure half of the macOS process reader (procs_darwin.go):
// decoding what the kernel hands back. It compiles everywhere so that Linux CI,
// which is where most of hv's tests run, checks the parsing too; only the
// sysctl calls themselves are darwin-only.

// parseProcArgs2 decodes a kern.procargs2 buffer into the executable path and
// argv.
//
// The layout is xnu's (bsd/kern/kern_sysctl.c, sysctl_procargsx):
//
//	int32 argc                 native byte order
//	exec_path \0               the path the image was exec'd from
//	\0 ...                     padding to a word boundary, any length
//	argv[0] \0 ... argv[argc-1] \0
//	envp[0] \0 ...             environment, then more padding and the
//	                           apple[] strings, none of which hv reads
//
// The environment directly follows argv with no marker between them, so argc
// is the only thing that says where the command line stops. A buffer that is
// shorter than argc says is kept as far as it goes: a truncated command line
// still identifies an agent, and a process that exited mid-read is the common
// cause. Empty arguments are dropped, as readArgv does for /proc, so both
// readers hand the registry the same shape.
func parseProcArgs2(b []byte) (exe string, argv []string, ok bool) {
	if len(b) < 4 {
		return "", nil, false
	}
	argc := int(int32(binary.NativeEndian.Uint32(b)))
	rest := b[4:]

	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		// No terminator at all: not a procargs2 buffer.
		return "", nil, false
	}
	exe = string(rest[:end])
	rest = rest[end:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}

	if argc < 0 {
		argc = 0
	}
	argv = make([]string, 0, min(argc, 64))
	for i := 0; i < argc && len(rest) > 0; i++ {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			end = len(rest) // a final, unterminated argument
		}
		if end > 0 {
			argv = append(argv, string(rest[:end]))
		}
		rest = rest[min(end+1, len(rest)):]
	}
	if len(argv) == 0 {
		argv = nil
	}
	return exe, argv, exe != "" || len(argv) > 0
}

// cString is a fixed-size, NUL-padded kernel string (p_comm, vip_path) as a Go
// string.
func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}
