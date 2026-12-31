package xray

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

// live is what the running Xray has, as far as a hot update can change it.
type live struct {
	// inbounds holds the accounts of each inbound by its tag; an inbound that
	// was not asked for its accounts has none.
	inbounds  map[string][]client
	outbounds []string
	rules     []string
}

// invalid is a configuration Xray refuses to build, in Xray's words.
type invalid struct{ words string }

func (e invalid) Error() string { return "xray refused the configuration: " + e.words }

// control is what the module does with an Xray program and the one running.
// A change is only asked for: some fail without saying so, which reading the
// state back shows. What Xray prints can hold keys and passwords, so none of
// it is logged or reported before mask.
type control interface {
	// test has the program in dir build the configuration as it would to start.
	test(ctx context.Context, dir string, d document) error
	// state reads what is running, the accounts of the inbounds named only.
	state(ctx context.Context, accountsOf []string) (live, error)
	// traffic reads how much each account carried in this process, those
	// removed since included, without resetting anything.
	traffic(ctx context.Context) (map[string]usage, error)

	addInbounds(ctx context.Context, inbounds []inbound) error
	removeInbounds(ctx context.Context, tags []string) error
	// addClients adds the accounts of each inbound given to the one that runs
	// under its tag.
	addClients(ctx context.Context, inbounds []inbound) error
	removeClients(ctx context.Context, tag string, emails []string) error
	addOutbounds(ctx context.Context, outbounds []xrayObject) error
	removeOutbounds(ctx context.Context, tags []string) error
	// replaceRules swaps the whole table at once: a connection meets the old
	// one or the new one, never an empty one.
	replaceRules(ctx context.Context, routing routingObject) error
	// observations are the last probes Xray made through its outbounds.
	observations(ctx context.Context) (map[string]observation, error)
	// reopenLog has Xray close its logs and open them again by their paths.
	reopenLog(ctx context.Context) error
}

// cli runs the official program: `xray run -test`, and `xray api` against the
// control socket of the running one.
type cli struct{ paths layout.Xray }

const (
	apiTimeout = "10"
	currentDir = "current"
)

func programFile(dir string) string { return filepath.Join(dir, "xray") }

// run passes input on stdin, so configurations never touch the disk.
func (c cli) run(ctx context.Context, dir string, input []byte, args ...string) (stdout []byte, err error) {
	cmd := exec.CommandContext(ctx, programFile(dir), args...)
	cmd.Dir = "/"
	cmd.Env = []string{"XRAY_LOCATION_ASSET=" + dir}
	cmd.Stdin = bytes.NewReader(input)
	return cmd.Output()
}

func (c cli) test(ctx context.Context, dir string, d document) error {
	out, err := c.run(ctx, dir, d.encode(), "run", "-test", "-c", "stdin:")
	var exit *exec.ExitError
	// Killed when ctx ended, it exits with -1 and judged nothing.
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return invalid{failure(string(out) + "\n" + string(exit.Stderr))}
	}
	return err
}

// startFailure begins the line in which Xray says why it gives up.
const startFailure = "Failed to start: "

// failure is why Xray did not start, from what it printed: the last line that
// says so, without the part every such line has, or else the last line.
func failure(output string) string {
	words, last := "", ""
	for line := range strings.Lines(output) {
		line = strings.TrimSpace(line)
		if said, found := strings.CutPrefix(line, startFailure); found {
			words = strings.TrimPrefix(strings.TrimPrefix(said, "main: "), "failed to load config files: [stdin:] > ")
		}
		if line != "" {
			last = line
		}
	}
	return cmp.Or(words, last)
}

func (c cli) api(ctx context.Context, input []byte, command string, args ...string) ([]byte, error) {
	// The command waits its whole timeout for a socket nothing listens on.
	dialer := net.Dialer{Timeout: time.Second}
	probe, err := dialer.DialContext(ctx, "unix", c.paths.APISocket())
	if err != nil {
		return nil, errors.New("the control socket of Xray does not answer")
	}
	probe.Close()
	args = append([]string{"api", command, "--server=unix://" + c.paths.APISocket(), "-timeout=" + apiTimeout}, args...)
	out, err := c.run(ctx, filepath.Join(c.paths.ProgramDir(), currentDir), input, args...)
	if err != nil {
		return nil, errors.New("xray api " + command + " failed")
	}
	return out, nil
}

func (c cli) list(ctx context.Context, into any, command string, args ...string) error {
	out, err := c.api(ctx, nil, command, args...)
	if err != nil {
		return err
	}
	if json.Unmarshal(out, into) != nil {
		return errors.New("xray api " + command + " is unreadable")
	}
	return nil
}

func (c cli) state(ctx context.Context, accountsOf []string) (live, error) {
	var tags struct {
		Inbounds []struct {
			Tag string `json:"tag"`
		} `json:"inbounds"`
		Outbounds []struct {
			Tag string `json:"tag"`
		} `json:"outbounds"`
		Rules []struct {
			RuleTag string `json:"ruleTag"`
		} `json:"rules"`
	}
	for _, args := range [][]string{{"lsi", "--isOnlyTags=true"}, {"lso"}, {"lsrules"}} {
		if err := c.list(ctx, &tags, args[0], args[1:]...); err != nil {
			return live{}, err
		}
	}
	have := live{inbounds: map[string][]client{}}
	for _, o := range tags.Outbounds {
		have.outbounds = append(have.outbounds, o.Tag)
	}
	for _, r := range tags.Rules {
		have.rules = append(have.rules, r.RuleTag)
	}
	for _, i := range tags.Inbounds {
		have.inbounds[i.Tag] = nil
		if !slices.Contains(accountsOf, i.Tag) {
			continue
		}
		var list struct {
			Users []struct {
				Email   string `json:"email"`
				Account struct {
					ID      string   `json:"id"`
					Flow    string   `json:"flow"`
					Reverse *reverse `json:"reverse"`
					Key     string   `json:"key"`
				} `json:"account"`
			} `json:"users"`
		}
		if err := c.list(ctx, &list, "inbounduser", "-tag="+i.Tag); err != nil {
			return live{}, err
		}
		for _, u := range list.Users {
			have.inbounds[i.Tag] = append(have.inbounds[i.Tag], client{
				Email: u.Email, ID: u.Account.ID, Password: u.Account.Key, Flow: u.Account.Flow, Reverse: u.Account.Reverse})
		}
	}
	return have, nil
}

func (c cli) traffic(ctx context.Context) (map[string]usage, error) {
	// Xray leaves out a count of zero, and the list when there is none.
	var list struct {
		Stats []struct {
			Name  string      `json:"name"`
			Value json.Number `json:"value"`
		} `json:"stat"`
	}
	if err := c.list(ctx, &list, "statsquery", "-pattern=user>>>"); err != nil {
		return nil, err
	}
	accounts := map[string]usage{}
	for _, stat := range list.Stats {
		parts := strings.Split(stat.Name, ">>>")
		if len(parts) != 4 || parts[0] != "user" || parts[2] != "traffic" || stat.Value == "" {
			continue
		}
		n, err := stat.Value.Int64()
		if err != nil || n < 0 {
			return nil, errors.New("xray api statsquery is unreadable")
		}
		u := accounts[parts[1]]
		switch parts[3] {
		case "uplink":
			u.up = n
		case "downlink":
			u.down = n
		}
		accounts[parts[1]] = u
	}
	return accounts, nil
}

func (c cli) send(ctx context.Context, body map[string]any, command string) error {
	input, _ := json.Marshal(body)
	_, err := c.api(ctx, input, command, "stdin:")
	return err
}

func (c cli) addInbounds(ctx context.Context, inbounds []inbound) error {
	return c.send(ctx, map[string]any{"inbounds": inbounds}, "adi")
}

func (c cli) addClients(ctx context.Context, inbounds []inbound) error {
	return c.send(ctx, map[string]any{"inbounds": inbounds}, "adu")
}

func (c cli) addOutbounds(ctx context.Context, outbounds []xrayObject) error {
	return c.send(ctx, map[string]any{"outbounds": outbounds}, "ado")
}

func (c cli) replaceRules(ctx context.Context, routing routingObject) error {
	return c.send(ctx, map[string]any{"routing": routing}, "adrules")
}

func (c cli) reopenLog(ctx context.Context) error {
	_, err := c.api(ctx, nil, "restartlogger")
	return err
}

// The removing commands read stdin when given no name.

func (c cli) removeInbounds(ctx context.Context, tags []string) error {
	_, err := c.api(ctx, nil, "rmi", tags...)
	return err
}

func (c cli) removeOutbounds(ctx context.Context, tags []string) error {
	_, err := c.api(ctx, nil, "rmo", tags...)
	return err
}

func (c cli) removeClients(ctx context.Context, tag string, emails []string) error {
	_, err := c.api(ctx, nil, "rmu", append([]string{"-tag=" + tag}, emails...)...)
	return err
}
