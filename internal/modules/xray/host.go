package xray

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/listeners"
)

const (
	unitName   = "akastr-xray.service"
	systemctl  = "/usr/bin/systemctl"
	journalctl = "/usr/bin/journalctl"
	// ticksPerSecond is how the kernel counts a process's start time towards
	// user space, whatever its own clock.
	ticksPerSecond = 100
)

// process is one run of Xray.
type process struct {
	// id tells every run apart, across reboots too: the boot, the process ID
	// and when it started.
	id        string
	pid       int
	startedAt time.Time
	// program is the directory of the program it runs, which stays that of
	// the old release until Xray is restarted.
	program string
}

// host is the service Xray runs in and the ports of the node.
type host interface {
	// installed reports whether the installer has set the service up and this
	// process may write what the service reads.
	installed() bool
	// process is the running Xray, nil when none runs.
	process(ctx context.Context) (*process, error)
	// start also has the service come up with the machine from now on.
	start(ctx context.Context) error
	stop(ctx context.Context) error
	// ports tells which of the wanted ports the process holds, and which
	// another program does, by its name.
	ports(pid int, wanted []listenPort) (held map[listenPort]bool, taken map[listenPort]string, err error)
	// output is the last lines Xray printed, its access log aside.
	output(ctx context.Context, lines int) (string, error)
}

type service struct {
	paths layout.Xray
	proc  string
}

func (s service) installed() bool {
	if _, err := os.Stat(s.paths.UnitFile); err != nil {
		return false
	}
	for _, dir := range []string{s.paths.ConfigDir(), s.paths.ProgramDir(), s.paths.LogDir()} {
		// The Agent's own service has to let it write there: one installed
		// before the module was switched on does not.
		if syscall.Access(dir, 2) != nil {
			return false
		}
	}
	return true
}

func (s service) process(ctx context.Context) (*process, error) {
	out, err := exec.CommandContext(ctx, systemctl, "show", unitName, "--property=ActiveState", "--property=MainPID").Output()
	if err != nil {
		return nil, fmt.Errorf("systemctl show: %w", err)
	}
	fields := map[string]string{}
	for line := range strings.Lines(string(out)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		fields[name] = value
	}
	pid, err := strconv.Atoi(fields["MainPID"])
	if err != nil || pid == 0 || fields["ActiveState"] != "active" {
		return nil, nil
	}
	p, err := readProcess(s.proc, pid)
	if err != nil {
		// It ended since systemd was asked.
		return nil, nil
	}
	return p, nil
}

func readProcess(proc string, pid int) (*process, error) {
	dir := filepath.Join(proc, strconv.Itoa(pid))
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return nil, err
	}
	// The command name may hold spaces and parentheses, so fields count from
	// its closing one; the start time is field 22 of the line.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 20 {
		return nil, errors.New("the process state is unreadable")
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return nil, err
	}
	boot, err := os.ReadFile(filepath.Join(proc, "sys/kernel/random/boot_id"))
	if err != nil {
		return nil, err
	}
	system, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return nil, err
	}
	var booted int64
	for line := range strings.Lines(string(system)) {
		if value, found := strings.CutPrefix(line, "btime "); found {
			booted, _ = strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		}
	}
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return nil, err
	}
	return &process{
		id: strings.TrimSpace(string(boot)) + "/" + strconv.Itoa(pid) + "/" + fields[19], pid: pid,
		startedAt: time.Unix(booted, 0).Add(time.Duration(ticks) * time.Second / ticksPerSecond).UTC(),
		program:   filepath.Dir(exe),
	}, nil
}

func (s service) start(ctx context.Context) error {
	if err := manage(ctx, "enable"); err != nil {
		return err
	}
	return manage(ctx, "start")
}

func (s service) stop(ctx context.Context) error { return manage(ctx, "stop") }

func manage(ctx context.Context, verb string) error {
	if out, err := exec.CommandContext(ctx, systemctl, verb, unitName).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", verb, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s service) ports(pid int, wanted []listenPort) (held map[listenPort]bool, taken map[listenPort]string, err error) {
	return readPorts(s.proc, pid, wanted)
}

func readPorts(proc string, pid int, wanted []listenPort) (held map[listenPort]bool, taken map[listenPort]string, err error) {
	sockets, err := listeners.Read(proc)
	if err != nil {
		return nil, nil, err
	}
	asked := map[listenPort]bool{}
	for _, port := range wanted {
		asked[port] = true
	}
	own := map[string]bool{}
	if pid != 0 {
		own = listeners.Inodes(proc, pid)
	}
	held, taken = map[listenPort]bool{}, map[listenPort]string{}
	var others map[string]string
	for _, socket := range sockets {
		port := listenPort{socket.Protocol, socket.Port}
		if !asked[port] {
			continue
		}
		if own[socket.Inode] {
			held[port] = true
			continue
		}
		if others == nil {
			others = map[string]string{}
			for id, name := range listeners.Processes(proc) {
				for inode := range listeners.Inodes(proc, id) {
					others[inode] = name
				}
			}
		}
		taken[port] = others[socket.Inode]
	}
	return held, taken, nil
}

func (s service) output(ctx context.Context, lines int) (string, error) {
	// The field matches what the service printed, not what systemd says of it.
	out, err := exec.CommandContext(ctx, journalctl, "--quiet", "--no-pager", "--output=cat",
		"--lines="+strconv.Itoa(lines), "_SYSTEMD_UNIT="+unitName).Output()
	return string(out), err
}
