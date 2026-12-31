// Package download fetches one file whose digest is known in advance. What
// was received is kept between attempts, so a node far from its source still
// finishes eventually.
package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// stallTimeout bounds how long a download may go without receiving a byte; a
// slow link may take as long as it needs.
const stallTimeout = time.Minute

const partialSuffix = ".partial"

// ErrDigest is a complete file that is not the one asked for.
var ErrDigest = errors.New("the downloaded file does not match the approved digest")

// Client suits downloads: nothing bounds them as a whole. Close its idle
// connections once done, or an interrupted redirect chain leaves the earlier
// hop's connection open until the server drops it.
func Client() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: time.Minute,
		IdleConnTimeout:       time.Minute,
	}}
}

// File is a file to fetch.
type File struct {
	URL       string
	UserAgent string
	// SHA256 is the digest it must have, in lower-case hex.
	SHA256 string
	// Limit is more bytes than it can have.
	Limit int64
}

// Path names the file in dir after what it must become, so that a different
// target never continues another one's bytes.
func (f File) Path(dir string) string { return filepath.Join(dir, f.SHA256+partialSuffix) }

// KeepOnly removes what earlier targets left in dir.
func KeepOnly(dir string, files ...File) {
	others, _ := filepath.Glob(filepath.Join(dir, "*"+partialSuffix))
	for _, other := range others {
		if !slices.ContainsFunc(files, func(f File) bool { return f.Path(dir) == other }) {
			_ = os.Remove(other)
		}
	}
}

// Fetch leaves the whole file, checked, at Path(dir), continuing what an
// earlier attempt left there. A file with another digest is discarded, so the
// next attempt starts over.
func Fetch(ctx context.Context, client *http.Client, f File, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(f.Path(dir), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	have := info.Size()
	if have > f.Limit {
		have = 0
	}
	if err := file.Truncate(have); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(stallTimeout, cancel)
	defer stall.Stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", f.UserAgent)
	if have > 0 {
		request.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusPartialContent && have > 0 && rangeStart(response) == have:
	case response.StatusCode == http.StatusRequestedRangeNotSatisfiable && have > 0:
		// Everything was received before; only the digest is left to check.
		return f.verify(dir)
	case response.StatusCode == http.StatusOK:
		have = 0
		if err := file.Truncate(0); err != nil {
			return err
		}
	default:
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	if _, err := file.Seek(have, io.SeekStart); err != nil {
		return err
	}
	body := &progress{reader: response.Body, stall: stall}
	if _, err := io.Copy(file, io.LimitReader(body, f.Limit-have+1)); err != nil {
		return err
	}
	return f.verify(dir)
}

func (f File) verify(dir string) error {
	file, err := os.Open(f.Path(dir))
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, file)
	if err != nil {
		return err
	}
	if size > f.Limit || hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
		_ = os.Remove(f.Path(dir))
		return ErrDigest
	}
	return nil
}

// rangeStart reads the first byte position of a Content-Range response.
func rangeStart(response *http.Response) int64 {
	value, ok := strings.CutPrefix(response.Header.Get("Content-Range"), "bytes ")
	if !ok {
		return -1
	}
	start, _, _ := strings.Cut(value, "-")
	n, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// progress restarts the stall timer whenever bytes arrive.
type progress struct {
	reader io.Reader
	stall  *time.Timer
}

func (p *progress) Read(b []byte) (int, error) {
	n, err := p.reader.Read(b)
	if n > 0 {
		p.stall.Reset(stallTimeout)
	}
	return n, err
}
