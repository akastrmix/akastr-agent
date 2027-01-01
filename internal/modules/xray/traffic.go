package xray

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/akastrmix/akastr-agent/internal/protocol"
	"github.com/akastrmix/akastr-agent/internal/state"
)

// Customers' usage and fair use are judged by these counts alone, so they may
// miss a little but never count anything twice.
//
// Xray counts each account's bytes from zero in every process, and keeps the
// count of an account that was removed. The Agent never resets it. It adds up
// how far the count moved since it looked last, and all of it once the process
// is another. Both what it added up and what it saw last are saved together
// before anything is reported, so an Agent that restarts, even one that could
// not save for a while, goes on exactly where the file is.
//
// An account's counter starts before Xray lets the account in, at what Xray
// says then: bytes from an earlier life of the account, or from before the
// file was lost, belong to a counter Cloud already has.

type usage struct{ up, down int64 }

// reading is what one Xray process said of every account.
type reading struct {
	process  string
	accounts map[string]usage
}

type counter struct {
	// ID tells Cloud which count this is: its total under a new ID is new.
	ID   string `json:"counter_id"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
	// LastUp and LastDown are what Xray said last.
	LastUp   int64 `json:"last_up"`
	LastDown int64 `json:"last_down"`
}

type trafficFile struct {
	Schema int `json:"schema"`
	// Process is the Xray the last values are from.
	Process  string             `json:"process"`
	Accounts map[string]counter `json:"accounts"`
}

type traffic struct {
	file *state.JSONFile

	mu       sync.Mutex
	process  string
	accounts map[string]counter
	// saved is what the file holds, the only thing that may be reported.
	saved map[string]counter
}

// openTraffic only reads: an update candidate builds its modules before it
// takes over. A lost or damaged file starts every counter anew, at what Xray
// says by then, and stops nobody.
func openTraffic(dir string) *traffic {
	t := &traffic{file: state.NewJSONFile(filepath.Join(dir, "traffic.json")), accounts: map[string]counter{}, saved: map[string]counter{}}
	var stored trafficFile
	found, err := t.file.Load(&stored)
	if err == nil && found {
		err = stored.check()
	}
	if err != nil {
		slog.Error("Xray traffic counts are lost; every account starts a new counter", "error", err.Error())
		return t
	}
	if found {
		t.process, t.accounts, t.saved = stored.Process, stored.Accounts, maps.Clone(stored.Accounts)
	}
	return t
}

func (f trafficFile) check() error {
	if f.Schema != 1 || f.Accounts == nil {
		return errors.New("unknown schema")
	}
	for email, c := range f.Accounts {
		if !protocol.ValidUUID(c.ID) || min(c.Up, c.Down, c.LastUp, c.LastDown) < 0 {
			return fmt.Errorf("counter of %s is damaged", email)
		}
	}
	return nil
}

// save writes the counts; the caller holds the lock. After a failure they stay
// in memory and go out with the next save.
func (t *traffic) save() error {
	if err := t.file.Save(trafficFile{Schema: 1, Process: t.process, Accounts: t.accounts}); err != nil {
		return saveError{err}
	}
	t.saved = maps.Clone(t.accounts)
	return nil
}

// saveError says the counts are not on disk, unlike an Xray that cannot be read.
type saveError struct{ err error }

func (e saveError) Error() string { return "xray traffic counts not saved: " + e.err.Error() }

// add takes in a reading; the caller holds the lock.
func (t *traffic) add(r reading) {
	same := r.process == t.process
	for email, c := range t.accounts {
		now := r.accounts[email]
		if !same {
			c.LastUp, c.LastDown = 0, 0
		}
		// Within one process a count only grows. Should it ever be lower,
		// nothing is added until it passes what was seen before.
		c.Up += max(0, now.up-c.LastUp)
		c.Down += max(0, now.down-c.LastDown)
		c.LastUp, c.LastDown = max(c.LastUp, now.up), max(c.LastDown, now.down)
		t.accounts[email] = c
	}
	t.process = r.process
}

// collect reads the running Xray and saves what it adds. The lock spans the
// reading: an older one taken in after a newer one would count twice.
func (t *traffic) collect(ctx context.Context, read func(context.Context) (reading, error)) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, err := read(ctx)
	if err != nil {
		return err
	}
	t.add(r)
	return t.save()
}

// admit starts the counters of accounts that have none, before Xray lets them
// in: at what the running Xray says of them, or at zero with read nil, when no
// Xray runs and the next one starts from zero as well. Nil says that all of
// them are saved, also those a save before this one failed on.
func (t *traffic) admit(ctx context.Context, emails map[string]bool, read func(context.Context) (reading, error)) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var missing []string
	unsaved := false
	for email := range emails {
		if _, found := t.accounts[email]; !found {
			missing = append(missing, email)
		}
		if _, found := t.saved[email]; !found {
			unsaved = true
		}
	}
	if len(missing) == 0 && !unsaved {
		return nil
	}
	var r reading
	if read != nil {
		var err error
		if r, err = read(ctx); err != nil {
			return err
		}
		t.add(r)
	}
	for _, email := range missing {
		seen := r.accounts[email]
		t.accounts[email] = counter{ID: protocol.NewUUID(), LastUp: seen.up, LastDown: seen.down}
	}
	return t.save()
}

// keepOnly drops the counters of accounts that are gone, once Xray let go of
// them.
func (t *traffic) keepOnly(emails map[string]bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := len(t.accounts)
	maps.DeleteFunc(t.accounts, func(email string, _ counter) bool { return !emails[email] })
	if len(t.accounts) == before {
		return nil
	}
	return t.save()
}

type accountTraffic struct {
	Email     string `json:"email"`
	CounterID string `json:"counter_id"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
}

// report lists the saved counts.
func (t *traffic) report() []accountTraffic {
	t.mu.Lock()
	defer t.mu.Unlock()
	list := make([]accountTraffic, 0, len(t.saved))
	for email, c := range t.saved {
		list = append(list, accountTraffic{Email: email, CounterID: c.ID, Up: c.Up, Down: c.Down})
	}
	slices.SortFunc(list, func(a, b accountTraffic) int { return cmp.Compare(a.Email, b.Email) })
	return list
}

var errNotRunning = errors.New("no Xray is running")

// read asks the running Xray for its counts, and makes sure they are of the
// process they are filed under.
func (m *Module) read(ctx context.Context) (reading, error) {
	before, err := m.host.process(ctx)
	if err != nil {
		return reading{}, err
	}
	if before == nil {
		return reading{}, errNotRunning
	}
	accounts, err := m.control.traffic(ctx)
	if err != nil {
		return reading{}, err
	}
	after, err := m.host.process(ctx)
	if err != nil {
		return reading{}, err
	}
	if after == nil || after.id != before.id {
		return reading{}, errors.New("Xray was restarted while its counts were read")
	}
	return reading{process: before.id, accounts: accounts}, nil
}
