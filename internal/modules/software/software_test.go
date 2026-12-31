package software

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

// The owner is told to rerun the install command by this alone. A node with
// the xray module needs both units; for any other, the Xray one is nothing to
// ask for.
func TestUnitsAreCurrent(t *testing.T) {
	paths := layout.Default()
	dir := t.TempDir()
	paths.UnitFile, paths.Xray.UnitFile = filepath.Join(dir, "agent"), filepath.Join(dir, "xray")
	write := func(path, unit string) {
		if err := os.WriteFile(path, []byte(unit), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(xray, want bool) {
		t.Helper()
		if got := read(paths, xray).UnitCurrent; got != want {
			t.Errorf("with the module %v: current %v, want %v", xray, got, want)
		}
	}
	check(false, false)
	write(paths.UnitFile, paths.Unit(false))
	check(false, true)
	check(true, false)
	write(paths.UnitFile, paths.Unit(true))
	check(true, false)
	write(paths.Xray.UnitFile, paths.Xray.Unit())
	check(true, true)
	write(paths.Xray.UnitFile, paths.Xray.Unit()+"\n")
	check(true, false)
}
