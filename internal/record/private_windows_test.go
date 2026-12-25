//go:build windows

package record

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestCreatePrivateDACL reads back the DACL a recording and hv's recordings
// directory were created with: protected (nothing inherited) and granting
// only the user and SYSTEM, like the control pipe's.
func TestCreatePrivateDACL(t *testing.T) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := u.User.Sid.String()
	dir := filepath.Join(t.TempDir(), "recordings")
	if err := MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a.cast")
	f, err := CreatePrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{}\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	for _, p := range []string{dir, path} {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		s := sd.String()
		if !strings.HasPrefix(s, "D:P") {
			t.Fatalf("%s: DACL %q is not protected", p, s)
		}
		for _, bad := range []string{";WD)", ";BU)", ";AU)", ";AN)", ";BA)"} {
			if strings.Contains(s, bad) {
				t.Fatalf("%s: DACL %q grants %s", p, s, strings.Trim(bad, ";)"))
			}
		}
		if !strings.Contains(s, sid) || !strings.Contains(s, ";SY)") {
			t.Fatalf("%s: DACL %q does not grant the user (%s) and SYSTEM", p, s, sid)
		}
	}
	if _, err := CreatePrivate(path); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("creating over an existing recording returned %v, want ErrExist", err)
	}
}
