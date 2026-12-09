package respond

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestQueueDirDACLIsUserAndSystemOnly is the Windows half of
// TestQueueFilesAreNotWorldReadable: the queue directory, and a queue file in
// it, are readable by the current account and SYSTEM and nobody else, and the
// directory's DACL is protected so a permissive parent cannot widen it.
//
// The "existing" case is the regression: a directory created before hv set a
// DACL (or by an older hv) inherits the temp dir's ACL, which on Windows
// includes BUILTIN\Administrators. It must be tightened, not trusted.
func TestQueueDirDACLIsUserAndSystemOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{{"new directory", false}, {"existing directory", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "hv", "queue")
			if tc.existing {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			q := &Queue{Dir: dir}
			if _, err := q.Add(sessA, "private note to an agent", ""); err != nil {
				t.Fatal(err)
			}

			sddl, control := assertOnlyUserAndSystem(t, dir)
			if control&windows.SE_DACL_PROTECTED == 0 {
				t.Errorf("queue dir DACL is not protected (inherits from its parent): %s", sddl)
			}
			assertOnlyUserAndSystem(t, filepath.Join(dir, sessA+".json"))
		})
	}
}

var aceRe = regexp.MustCompile(`\(([^)]*)\)`)

// assertOnlyUserAndSystem reads path's DACL and fails unless every ACE allows
// the current account or SYSTEM, and both are present. It returns the SDDL
// and the descriptor's control flags.
func assertOnlyUserAndSystem(t *testing.T, path string) (string, windows.SECURITY_DESCRIPTOR_CONTROL) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read DACL of %s: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("read control flags of %s: %v", path, err)
	}
	sddl := sd.String()
	// Only the DACL part: the owner and group may print too, and an owner of
	// BA is not a grant.
	if i := strings.Index(sddl, "D:"); i >= 0 {
		sddl = sddl[i:]
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	aces := aceRe.FindAllStringSubmatch(sddl, -1)
	if len(aces) == 0 {
		t.Fatalf("%s has no ACEs (a NULL or empty DACL): %s", path, sddl)
	}
	sawUser, sawSystem := false, false
	for _, m := range aces {
		f := strings.Split(m[1], ";")
		if len(f) < 6 {
			t.Fatalf("unparseable ACE %q in %s", m[1], sddl)
		}
		if f[0] != "A" {
			continue // a deny ACE only narrows access
		}
		// The trustee may be an alias (SY, or LA for the built-in
		// Administrator account) or a full SID; StringToSid resolves both.
		sid, err := windows.StringToSid(f[5])
		if err != nil {
			t.Fatalf("ACE trustee %q in %s: %v", f[5], sddl, err)
		}
		switch {
		case sid.Equals(u.User.Sid):
			sawUser = true
		case sid.Equals(system):
			sawSystem = true
		default:
			t.Errorf("%s grants access to %s, which is neither this account nor SYSTEM: %s", path, f[5], sddl)
		}
	}
	if !sawUser || !sawSystem {
		t.Errorf("%s DACL lacks the account (%v) or SYSTEM (%v): %s", path, sawUser, sawSystem, sddl)
	}
	return sddl, control
}
