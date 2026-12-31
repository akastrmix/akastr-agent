package layout

import (
	"fmt"
	"path/filepath"
)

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

// Unit is the systemd unit of the Xray service. It starts from the stored
// configuration and needs neither the Agent nor Cloud. Ordered before the
// Agent, it stops after it, so the Agent counts the last traffic before a
// reboot. Restarts have no limit: until a port is free or a file repaired,
// trying again is all there is to do. The runtime directory is made anew for
// every start, which a killed Xray needs: it leaves its socket behind, and
// another would not start over it.
func (x Xray) Unit() string {
	current := filepath.Join(x.ProgramDir(), "current")
	return fmt.Sprintf(`[Unit]
Description=Akastr Xray
After=network.target nss-lookup.target
Before=akastr-agent.service
StartLimitIntervalSec=0

[Service]
Type=exec
User=%[1]s
Group=%[1]s
ExecStart=%[2]s/xray run -c %[3]s
Environment=XRAY_LOCATION_ASSET=%[2]s
Environment=XRAY_BUF_SPLICE=disable
Restart=always
RestartSec=3s
TimeoutStopSec=10s
UMask=0077
LimitNOFILE=1048576
RuntimeDirectory=%[4]s
RuntimeDirectoryMode=0700
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=%[5]s
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true

[Install]
WantedBy=multi-user.target
`, XrayUser, current, x.ConfigFile(), filepath.Base(x.RunDir), x.LogDir())
}
