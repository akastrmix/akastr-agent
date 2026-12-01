package connectionrecords

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/akastrmix/akastr-agent/internal/state"
)

const (
	queueFile = "queue.jsonl"
	stateFile = "state.json"
	// maxQueued bounds the queue file, which is all the disk the queue
	// takes: days of the busiest node.
	maxQueued = 200 << 20
	// minFree is left to Xray, 3x-ui and the rest of the node.
	minFree = 1 << 30
)

var (
	errLowSpace  = errors.New("less than 1 GiB free on the file system")
	errQueueFull = errors.New("queue full")
)

// saved is state.json.
type saved struct {
	// LastLineAt is the time of the last log line whose records are on disk.
	LastLineAt string `json:"last_line_at,omitempty"`
	// Head is where the queue starts in queue.jsonl: the records before it
	// were acknowledged or dropped.
	Head int64 `json:"head"`
	// Gaps are those Cloud has not acknowledged yet.
	Gaps []gap `json:"gaps,omitempty"`
}

// spool is the queue of records waiting for Cloud on disk: queue.jsonl holds
// one record a line in the order they were made, and state.json where the
// queue starts in it, the last line queued and the gaps. A record leaves only
// once Cloud acknowledges its batch, or is dropped as one of the oldest when
// the file would grow past its limit. The space before the start is given
// back by moving the queue to the front of the same file, so the file is all
// the disk the queue takes.
//
// Writes are ordered so that a crash at any point leaves what was there
// before or what is there after: each write is synced before it counts,
// state.json is saved after the records it describes and before the records
// it no longer counts are written over, and the gap of a drop is saved with
// it. A crash at worst sends again records Cloud has, which it keeps once.
// Only the goroutine that sends uses it.
type spool struct {
	dir   string
	file  *os.File
	size  int64
	saved saved
	state *state.JSONFile
	// limit bounds the file, and free tells the space left on its file
	// system.
	limit int64
	free  func(dir string) (int64, error)
}

func openSpool(dir string, from saved, limit int64, free func(string) (int64, error)) (*spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// The queue is customers' browsing history.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	// v1.31.0 rewrote the queue through this file, which a crash could leave.
	// Remove once every node with connection records has run v1.31.1.
	if err := os.Remove(filepath.Join(dir, ".queue.jsonl.new")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, queueFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	s := &spool{dir: dir, file: file, saved: from, state: state.NewJSONFile(filepath.Join(dir, stateFile)), limit: limit, free: free}
	if err := s.recover(); err != nil {
		file.Close()
		return nil, err
	}
	return s, nil
}

// recover drops a line a crash left half written, which never counted, and
// starts the queue over when its saved start is not the start of a line. A
// start past the end, which a crash during a compaction leaves, is saved as
// zero at once: kept on disk, it would land among the records written next.
func (s *spool) recover() error {
	if err := s.file.Chmod(0o600); err != nil {
		return err
	}
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	end, err := lineEnd(s.file, info.Size())
	if err != nil {
		return err
	}
	if end < info.Size() {
		if err := s.file.Truncate(end); err != nil {
			return err
		}
	}
	s.size = end
	if head := s.saved.Head; head < 0 || head > end || (head > 0 && !lineStart(s.file, head)) {
		s.saved.Head = 0
		return s.save()
	}
	return nil
}

// lineEnd returns where the last complete line of f ends.
func lineEnd(f *os.File, size int64) (int64, error) {
	buf := make([]byte, 64<<10)
	for end := size; end > 0; {
		from := max(0, end-int64(len(buf)))
		chunk := buf[:end-from]
		if _, err := f.ReadAt(chunk, from); err != nil && err != io.EOF {
			return 0, err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return from + int64(i) + 1, nil
		}
		end = from
	}
	return 0, nil
}

func lineStart(f *os.File, off int64) bool {
	b := make([]byte, 1)
	_, err := f.ReadAt(b, off-1)
	return err == nil && b[0] == '\n'
}

func freeSpace(dir string) (int64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return int64(fs.Bavail) * fs.Bsize, nil
}

func (s *spool) close() { s.file.Close() }

func (s *spool) save() error { return s.state.Save(s.saved) }

// queued is how much of the file is waiting.
func (s *spool) queued() int64 { return s.size - s.saved.Head }

// append adds encoded lines to the queue, unless the file would grow past its
// limit or the file system be left with less than minFree: writing stops
// before the node's disk fills.
func (s *spool) append(data []byte) error {
	if s.size+int64(len(data)) > s.limit {
		return errQueueFull
	}
	free, err := s.free(s.dir)
	if err != nil {
		return err
	}
	if free-int64(len(data)) < minFree {
		return errLowSpace
	}
	if _, err := s.file.WriteAt(data, s.size); err != nil {
		_ = s.file.Truncate(s.size)
		return err
	}
	if err := s.file.Sync(); err != nil {
		_ = s.file.Truncate(s.size)
		return err
	}
	s.size += int64(len(data))
	return nil
}

// scan passes each line from skip bytes past the queue's start, without its
// newline, until take returns false, and returns how many bytes the lines it
// passed fill.
func (s *spool) scan(skip int64, take func(line []byte) bool) (int64, error) {
	r := bufio.NewReaderSize(io.NewSectionReader(s.file, s.saved.Head+skip, s.queued()-skip), 64<<10)
	var read int64
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return read, nil
		}
		if err != nil {
			return read, err
		}
		read += int64(len(line))
		if !take(line[:len(line)-1]) {
			return read, nil
		}
	}
}

// read returns up to n records from skip bytes past the queue's start, as
// they were written, and how many bytes they fill. A line that is not a JSON
// object, which only a damaged disk writes, is passed over.
func (s *spool) read(skip int64, n int) ([]json.RawMessage, int64, error) {
	records := make([]json.RawMessage, 0, min(n, 64))
	size, err := s.scan(skip, func(line []byte) bool {
		if bytes.HasPrefix(line, []byte("{")) && json.Valid(line) {
			records = append(records, line)
		}
		return len(records) < n
	})
	return records, size, err
}

// fits reports whether need more bytes fit the file as it is or once
// compacted.
func (s *spool) fits(need int64) bool {
	return s.size+need <= s.limit || (s.compactable() && s.queued()+need <= s.limit)
}

// drop moves the queue's start past the oldest records until the queue is
// shorter than what is before it, so that it can be compacted, and need more
// bytes then fit; it returns their gap. Nothing is written: the caller saves
// the gap with the new start before the compaction gives their space back.
func (s *spool) drop(need int64) (gap, error) {
	g := gap{Reason: backlogFull}
	head := s.saved.Head
	dropped, err := s.scan(0, func(line []byte) bool {
		var t times
		if json.Unmarshal(line, &t) == nil && t.At != "" {
			g.widen(t.gapTime(), t.gapTime())
		}
		g.Lost++
		head += int64(len(line)) + 1
		left := s.size - head
		return head <= left || left+need > s.limit
	})
	if err != nil {
		return gap{}, err
	}
	s.saved.Head += dropped
	return g, nil
}

// compactable reports whether the queue is shorter than what is before it,
// which is when compact gives that space back.
func (s *spool) compactable() bool { return s.saved.Head > s.queued() }

// compact moves the queue to the front of its file and cuts off the rest. As
// the queue is shorter than what is before it, the copy never writes over a
// record not copied yet, and the start saved before it is past the end of the
// cut file, which recover reads as zero: a crash at any point loses nothing.
func (s *spool) compact() error {
	head, n := s.saved.Head, s.queued()
	if n > 0 {
		if err := s.save(); err != nil {
			return err
		}
		if _, err := io.Copy(io.NewOffsetWriter(s.file, 0), io.NewSectionReader(s.file, head, n)); err != nil {
			return err
		}
		if err := s.file.Sync(); err != nil {
			return err
		}
	}
	if err := s.file.Truncate(n); err != nil {
		return err
	}
	s.size, s.saved.Head = n, 0
	if err := s.file.Sync(); err != nil {
		return err
	}
	return s.save()
}
