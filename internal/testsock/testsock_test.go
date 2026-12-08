package testsock

import (
	"os"
	"runtime"
	"testing"
)

// TestASocketPathFromALongTestNameStillFitsInSunPath: the name of this test is
// deliberately long, because the test name is what pushed t.TempDir() past
// macOS's 104-byte limit. 103 is that limit less the terminator.
func TestASocketPathFromALongTestNameStillFitsInSunPathEvenOnMacOSWithItsLongTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes, no sun_path")
	}
	p := Path(t, "upgrade-helper.sock")
	if len(p) > 103 {
		t.Fatalf("%q is %d bytes, over the 103 a socket path may use on macOS", p, len(p))
	}
}

func TestDirIsPrivateAndRemovedAfterTheTest(t *testing.T) {
	var dir string
	t.Run("inner", func(t *testing.T) {
		dir = Dir(t)
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
			t.Errorf("mode %o, want 700: tests put control sockets here", fi.Mode().Perm())
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("%s survived its test: %v", dir, err)
	}
}
