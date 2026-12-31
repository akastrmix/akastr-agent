package layout

import "path/filepath"

// XrayUser is the system user and group the Xray service runs as.
const XrayUser = "akastr-xray"

// Xray is where the Xray service and what it needs live, for nodes that run
// the xray module. Only the installer writes the unit; the running Agent
// writes the rest.
//
//	/var/lib/akastr-xray/
//	  config/config.json          root and the Xray group may read it: it
//	                              holds private keys and accounts
//	  program/current -> a        the release in use
//	  program/{a,b}/              xray, geoip.dat, geosite.dat, release.json
//	  program/download/           downloads continued between attempts
//	  log/access.log              written by Xray, rotated by the Agent
//	/run/akastr-xray/api.sock     Xray's control interface, its user's alone
type Xray struct {
	Dir      string
	RunDir   string
	UnitFile string
}

func (x Xray) ConfigDir() string  { return filepath.Join(x.Dir, "config") }
func (x Xray) ConfigFile() string { return filepath.Join(x.ConfigDir(), "config.json") }
func (x Xray) ProgramDir() string { return filepath.Join(x.Dir, "program") }
func (x Xray) LogDir() string     { return filepath.Join(x.Dir, "log") }
func (x Xray) AccessLog() string  { return filepath.Join(x.LogDir(), "access.log") }
func (x Xray) APISocket() string  { return filepath.Join(x.RunDir, "api.sock") }
