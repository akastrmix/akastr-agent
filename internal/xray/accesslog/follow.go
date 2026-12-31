package accesslog

import (
	"bytes"
	"io"
	"os"
	"syscall"
)

const (
	// maxRead bounds one poll; a longer backlog is read over later polls,
	// and a first open starts this far before the end.
	maxRead = 4 << 20
	maxLine = 4096
)

// follower reads what is appended to one file. It keeps the file open, so it
// reads on after the file was renamed.
type follower struct {
	file    *os.File
	off     int64
	partial []byte
	// skip drops text up to the next newline: a line whose start was not read.
	skip bool
	// backlog marks the lines of the next poll as already there on opening.
	backlog bool
	buf     []byte
}

// follow opens a file at its start, or so close to its end that one poll
// reaches it. backlog says its lines may be old.
func follow(path string, backlog bool) (*follower, error) {
	// Xray's own user may write in this directory, so a link there could lead
	// the Agent anywhere.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	f := &follower{file: file, backlog: backlog, buf: make([]byte, 64<<10)}
	if backlog && info.Size() > maxRead {
		f.off, f.skip = info.Size()-maxRead, true
	}
	return f, nil
}

func (f *follower) close() {
	if f != nil {
		f.file.Close()
	}
}

// replaced reports whether another file is at path now.
func (f *follower) replaced(path string) bool {
	now, err := os.Stat(path)
	if err != nil {
		return false
	}
	own, err := f.file.Stat()
	return err == nil && !os.SameFile(own, now)
}

// poll passes every complete line appended since the last one and reports
// whether there was anything. A file someone emptied starts again at zero.
func (f *follower) poll(emit func(line []byte, backlog bool)) (bool, error) {
	if info, err := f.file.Stat(); err == nil && info.Size() < f.off {
		f.off, f.partial, f.skip = 0, f.partial[:0], false
	}
	backlog := f.backlog
	f.backlog = false
	read := 0
	for read < maxRead {
		n, err := f.file.ReadAt(f.buf, f.off)
		f.off += int64(n)
		read += n
		f.split(f.buf[:n], func(b []byte) { emit(b, backlog) })
		if err == io.EOF || n == 0 {
			break
		}
		if err != nil {
			return read > 0, err
		}
	}
	return read > 0, nil
}

func (f *follower) split(data []byte, emit func([]byte)) {
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			if f.skip || len(f.partial)+len(data) > maxLine {
				f.partial, f.skip = f.partial[:0], true
			} else {
				f.partial = append(f.partial, data...)
			}
			return
		}
		if !f.skip && len(f.partial)+i <= maxLine {
			emit(append(f.partial, data[:i]...))
		}
		f.partial, f.skip = f.partial[:0], false
		data = data[i+1:]
	}
}
