package install

import (
	"context"
	"errors"
	"os"
	"os/user"
	"strconv"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

const xrayServiceName = "akastr-xray.service"

var ErrNoUser = errors.New("the Xray service has no user")

// installXray provides what the Agent's own service cannot: the Xray
// service, its user and its directories. The Agent fills them in and starts
// the service; one that runs already keeps running, and takes a changed unit
// with its next start.
func installXray(ctx context.Context, o Options) error {
	find := o.XrayUser
	if find == nil {
		find = xrayUser
	}
	uid, gid, err := find()
	if errors.Is(err, ErrNoUser) {
		if err := o.System(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/nonexistent",
			"--shell", "/usr/sbin/nologin", layout.XrayUser); err != nil {
			return err
		}
		uid, gid, err = find()
	}
	if err != nil {
		return err
	}
	paths := o.Layout.Xray
	// The installer runs as root; what is not Xray's own is its.
	self, group := os.Geteuid(), os.Getegid()
	for _, dir := range []struct {
		path string
		mode os.FileMode
		uid  int
		gid  int
	}{
		{paths.Dir, 0o755, self, group},
		{paths.ProgramDir(), 0o755, self, group},
		{paths.ConfigDir(), 0o750, self, gid},
		{paths.LogDir(), 0o750, uid, gid},
	} {
		if err := os.MkdirAll(dir.path, 0o700); err != nil {
			return err
		}
		if err := os.Chown(dir.path, dir.uid, dir.gid); err != nil {
			return err
		}
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return err
		}
	}
	return layout.WriteFile(paths.UnitFile, []byte(paths.Unit()), 0o644)
}

func xrayUser() (uid, gid int, err error) {
	account, err := user.Lookup(layout.XrayUser)
	var unknown user.UnknownUserError
	if errors.As(err, &unknown) {
		return 0, 0, ErrNoUser
	}
	if err != nil {
		return 0, 0, err
	}
	if uid, err = strconv.Atoi(account.Uid); err != nil {
		return 0, 0, err
	}
	gid, err = strconv.Atoi(account.Gid)
	return uid, gid, err
}

// removeXray removes the service, already stopped with its module, and its
// user and files. It reports whether there was a unit.
func removeXray(ctx context.Context, paths layout.Xray, system System) (installed bool, err error) {
	if _, err := os.Stat(paths.UnitFile); err == nil {
		installed = true
		resetFailed(ctx, system, xrayServiceName)
		if err := os.Remove(paths.UnitFile); err != nil {
			return installed, err
		}
	}
	if err := os.RemoveAll(paths.Dir); err != nil {
		return installed, err
	}
	if _, _, err := xrayUser(); err == nil {
		if err := system(ctx, "userdel", layout.XrayUser); err != nil {
			return installed, err
		}
	}
	return installed, nil
}
