package weblog

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Tailer follows log files the way `tail -F` does, and counts. It runs in
// the root helper and keeps no line: only totals per file and, for error
// logs, per cleaned-up message.
type Tailer struct {
	// MaxRead is the most it reads of one file per call: a file that grew
	// more is read from that far before its end, and the rest counted as
	// skipped. Default 64 MiB.
	MaxRead int64

	mu    sync.Mutex
	epoch int64
	files map[string]*tailed
}

type tailed struct {
	access bool
	info   os.FileInfo // the file as it was last read: a different one has replaced it
	off    int64
	carry  []byte // the start of a line not finished yet
	skip   bool   // the next line is the tail of one jumped into

	requests, errors, skipped uint64
	lines                     map[lineKey]uint64
}

type lineKey struct{ level, msg string }

const maxLine = 4096 // longer lines are judged by their start

// NewTailer starts with no file followed.
func NewTailer() *Tailer {
	return &Tailer{epoch: time.Now().UnixNano(), files: map[string]*tailed{}}
}

// Read follows every file cfg's globs match, reading what each gained
// since the last call. A file is first read from its end: what it held
// before isn't counted. A file replaced (rotated) or truncated is read from
// its start.
func (t *Tailer) Read(cfg Config) Reading {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := Reading{Epoch: t.epoch, Access: []AccessCount{}, Errors: []ErrorCount{}}
	seen := map[string]bool{}
	for _, kind := range []struct {
		globs  []string
		access bool
	}{{cfg.AccessGlobs(), true}, {cfg.ErrorGlobs(), false}} {
		for _, g := range kind.globs {
			paths, _ := filepath.Glob(g)
			for _, p := range paths {
				if seen[p] {
					continue
				}
				if len(seen) >= MaxFiles {
					r.Problems = append(r.Problems, fmt.Sprintf("more than %d files: the rest aren't read", MaxFiles))
					break
				}
				seen[p] = true
				f := t.files[p]
				if f == nil || f.access != kind.access {
					f = &tailed{access: kind.access, lines: map[lineKey]uint64{}}
					t.files[p] = f
				}
				if err := t.follow(p, f); err != nil {
					r.Problems = append(r.Problems, err.Error())
				}
				if f.access {
					r.Access = append(r.Access, AccessCount{File: p, Requests: f.requests, Errors: f.errors, Skipped: f.skipped})
					continue
				}
				ec := ErrorCount{File: p, Lines: []LineCount{}}
				for k, n := range f.lines {
					ec.Lines = append(ec.Lines, LineCount{Level: k.level, Message: k.msg, Count: n})
				}
				sort.Slice(ec.Lines, func(i, j int) bool {
					if ec.Lines[i].Level != ec.Lines[j].Level {
						return levels[ec.Lines[i].Level] < levels[ec.Lines[j].Level]
					}
					return ec.Lines[i].Message < ec.Lines[j].Message
				})
				r.Errors = append(r.Errors, ec)
			}
		}
	}
	for p := range t.files {
		if !seen[p] {
			delete(t.files, p)
		}
	}
	return r
}

func (t *Tailer) follow(path string, f *tailed) error {
	fh, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) { // gone between the glob and now: rotated
			return nil
		}
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	switch {
	case f.info == nil: // first seen: from its end
		f.info, f.off = st, size
		return nil
	case !os.SameFile(f.info, st) || size < f.off:
		f.off, f.carry, f.skip = 0, f.carry[:0], false
	}
	f.info = st
	maxRead := t.MaxRead
	if maxRead <= 0 {
		maxRead = 64 << 20
	}
	if size-f.off > maxRead {
		f.skipped += uint64(size - maxRead - f.off)
		f.off, f.carry, f.skip = size-maxRead, f.carry[:0], true
	}
	if size == f.off {
		return nil
	}
	if _, err := fh.Seek(f.off, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReaderSize(io.LimitReader(fh, size-f.off), 64<<10)
	for {
		b, err := br.ReadSlice('\n')
		f.off += int64(len(b))
		if len(f.carry) < maxLine {
			f.carry = append(f.carry, b[:min(len(b), maxLine-len(f.carry))]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil { // the end, mid-line or not: what's in carry waits for the rest
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("%s: %w", path, err)
		}
		if f.skip {
			f.skip = false
		} else {
			f.count(f.carry)
		}
		f.carry = f.carry[:0]
	}
}

func (f *tailed) count(line []byte) {
	if len(line) <= 1 {
		return
	}
	if f.access {
		f.requests++
		if Status(line) >= 500 {
			f.errors++
		}
		return
	}
	level, msg, ok := ErrorLine(line)
	if !ok || !Serious(level) {
		return
	}
	k := lineKey{level, msg}
	if _, have := f.lines[k]; !have && len(f.lines) >= MaxMessages {
		k.msg = "(other messages)"
	}
	f.lines[k]++
}
