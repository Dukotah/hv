package fleet

import (
	"encoding/binary"
	"reflect"
	"testing"
)

// procargs2 builds a kern.procargs2 buffer the way xnu lays it out: argc, the
// exec path, NUL padding, argv, then the environment, which the parser must
// stop short of. The samples below follow the shapes `sysctl kern.procargs2`
// returns on macOS for the agents hv looks for: an npm-installed agent is
// node running a script, a native one is its own image.
func procargs2(argc int, exe string, pad int, rest ...string) []byte {
	b := binary.NativeEndian.AppendUint32(nil, uint32(int32(argc)))
	b = append(b, exe...)
	b = append(b, 0)
	b = append(b, make([]byte, pad)...)
	for _, s := range rest {
		b = append(b, s...)
		b = append(b, 0)
	}
	return b
}

func TestParseProcArgs2(t *testing.T) {
	env := []string{"HOME=/Users/dev", "TERM=xterm-256color", "PATH=/usr/bin:/bin"}
	cases := []struct {
		name     string
		in       []byte
		wantExe  string
		wantArgv []string
		wantOK   bool
	}{
		{
			name:     "native claude, padded to a word boundary, env after argv",
			in:       procargs2(3, "/Users/dev/.local/share/claude/versions/2.0.31", 5, append([]string{"claude", "--model", "opus"}, env...)...),
			wantExe:  "/Users/dev/.local/share/claude/versions/2.0.31",
			wantArgv: []string{"claude", "--model", "opus"},
			wantOK:   true,
		},
		{
			name:     "npm agent: node running the script, which is what identifies it",
			in:       procargs2(2, "/opt/homebrew/Cellar/node/23.1.0/bin/node", 7, append([]string{"node", "/opt/homebrew/bin/gemini"}, env...)...),
			wantExe:  "/opt/homebrew/Cellar/node/23.1.0/bin/node",
			wantArgv: []string{"node", "/opt/homebrew/bin/gemini"},
			wantOK:   true,
		},
		{
			name:     "no padding at all",
			in:       procargs2(1, "/bin/zsh", 0, "-zsh", "SHELL=/bin/zsh"),
			wantExe:  "/bin/zsh",
			wantArgv: []string{"-zsh"},
			wantOK:   true,
		},
		{
			name:     "empty arguments are dropped, as readArgv drops them for /proc",
			in:       procargs2(4, "/usr/bin/codex", 2, "codex", "", "exec", "", "X=1"),
			wantExe:  "/usr/bin/codex",
			wantArgv: []string{"codex", "exec"},
			wantOK:   true,
		},
		{
			name:     "a buffer cut short keeps what it has",
			in:       procargs2(3, "/usr/local/bin/aider", 3, "aider", "--yes")[:len(procargs2(3, "/usr/local/bin/aider", 3, "aider", "--yes"))-1],
			wantExe:  "/usr/local/bin/aider",
			wantArgv: []string{"aider", "--yes"},
			wantOK:   true,
		},
		{
			name:     "argc zero: the exec path alone still identifies",
			in:       procargs2(0, "/usr/local/bin/goose", 4, "SOME=env"),
			wantExe:  "/usr/local/bin/goose",
			wantArgv: nil,
			wantOK:   true,
		},
		{
			name:   "too short for argc",
			in:     []byte{1, 0},
			wantOK: false,
		},
		{
			name:   "no terminator after the exec path",
			in:     append(binary.NativeEndian.AppendUint32(nil, 1), "/bin/sh"...),
			wantOK: false,
		},
		{
			name:     "negative argc is treated as none",
			in:       procargs2(-1, "/bin/sh", 1, "sh"),
			wantExe:  "/bin/sh",
			wantArgv: nil,
			wantOK:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exe, argv, ok := parseProcArgs2(tc.in)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if exe != tc.wantExe {
				t.Errorf("exe = %q, want %q", exe, tc.wantExe)
			}
			if !reflect.DeepEqual(argv, tc.wantArgv) {
				t.Errorf("argv = %q, want %q (anything more has read into the environment)", argv, tc.wantArgv)
			}
		})
	}
}

func TestCString(t *testing.T) {
	var comm [17]byte
	copy(comm[:], "claude")
	if got := cString(comm[:]); got != "claude" {
		t.Errorf("cString = %q", got)
	}
	full := []byte("exactly16bytes!!")
	if got := cString(full); got != "exactly16bytes!!" {
		t.Errorf("an unterminated buffer must be kept whole, got %q", got)
	}
}
