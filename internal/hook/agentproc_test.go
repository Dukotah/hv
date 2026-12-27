package hook

import (
	"runtime"
	"testing"
)

func TestAgentProcess(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("walks a fake /proc; Windows and macOS read the real process table")
	}
	tests := []struct {
		name string
		// chain is walked from the first element upward: pid, comm, ppid.
		procs     [][3]any
		start     int
		wantPID   int
		wantTicks int64
	}{
		{
			name: "hook under a shell under claude",
			procs: [][3]any{
				{4000, "bash", 3000},
				{3000, "claude", 1},
			},
			start: 4000, wantPID: 3000, wantTicks: 3000,
		},
		{
			name:  "hook spawned directly by claude",
			procs: [][3]any{{3000, "claude", 1}},
			start: 3000, wantPID: 3000, wantTicks: 3000,
		},
		{
			name: "no agent anywhere in the ancestry",
			procs: [][3]any{
				{4000, "bash", 3000},
				{3000, "systemd", 1},
			},
			start: 4000, wantPID: 0,
		},
		{
			name:  "unreadable process",
			procs: nil,
			start: 4000, wantPID: 0,
		},
		{
			name: "a cycle cannot hang the walk",
			procs: [][3]any{
				{4000, "bash", 4001},
				{4001, "bash", 4000},
			},
			start: 4000, wantPID: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, p := range tc.procs {
				pid := p[0].(int)
				mkStat(t, root, pid, p[1].(string), p[2].(int), int64(pid))
			}
			oldRoot, oldPPID := procRoot, hookParentPID
			procRoot, hookParentPID = root, func() int { return tc.start }
			t.Cleanup(func() { procRoot, hookParentPID = oldRoot, oldPPID })

			pid, ticks := agentProcess()
			if pid != tc.wantPID {
				t.Fatalf("agentProcess pid = %d, want %d", pid, tc.wantPID)
			}
			if tc.wantTicks != 0 && ticks != tc.wantTicks {
				t.Fatalf("agentProcess ticks = %d, want %d", ticks, tc.wantTicks)
			}
		})
	}
}

func TestIsAgentComm(t *testing.T) {
	for _, c := range []struct {
		comm string
		want bool
	}{
		{"claude", true},
		{"CLAUDE", true},
		{"claude.exe", true},
		{"node", true},
		{"codex", true},
		{"codex.exe", true},
		{"gemini", true},
		{"cursor-agent", true},
		{"python", false},
		{"bash", false},
		{"", false},
		{"claude-wrapper", false},
	} {
		if got := isAgentComm(c.comm); got != c.want {
			t.Errorf("isAgentComm(%q) = %v, want %v", c.comm, got, c.want)
		}
	}
}
