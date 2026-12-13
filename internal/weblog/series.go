package weblog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/cairnobs/cairnobs/internal/report"
)

// Window is what a report judges: the last 15 minutes. Day is the 24 hours
// before it, the baseline.
const (
	Window  = 15
	Day     = 24 * 60
	minutes = Day + Window
)

// ring is one count per minute over the last minutes.
type ring struct {
	First int64           `json:"first"` // the first minute watched (Unix minutes)
	Head  int64           `json:"head"`  // the latest minute in N
	N     [minutes]uint32 `json:"n"`
	Last  time.Time       `json:"last,omitzero"` // when it last went up
}

func (r *ring) add(m int64, n uint64, now time.Time) {
	if m > r.Head {
		for x := max(r.Head+1, m-minutes+1); x <= m; x++ {
			r.N[x%minutes] = 0
		}
		r.Head = m
	}
	if m <= r.Head-minutes || n == 0 {
		return
	}
	r.N[m%minutes] += uint32(min(n, 1<<31))
	r.Last = now
}

// sum counts minutes from to to, both included, of those watched.
func (r *ring) sum(from, to int64) (total int, watched int) {
	from = max(from, r.First, r.Head-minutes+1)
	for m := from; m <= to; m++ {
		watched++
		if m <= r.Head {
			total += int(r.N[m%minutes])
		}
	}
	return total, watched
}

// Series is the agent's side: the helper's running totals turned into
// minutes, a day of them kept, and kept across the agent's restarts in a
// file.
type Series struct {
	path string

	Epoch int64             `json:"epoch"` // the helper's, for Prev
	Prev  map[string]uint64 `json:"prev"`  // the last totals, by series
	Rings map[string]*ring  `json:"rings"`
	Files []string          `json:"files"`           // the access logs of the last reading, in order
	Logs  []string          `json:"logs"`            // the error logs of the last reading
	Probs []string          `json:"probs,omitempty"` // its problems
	Saved time.Time         `json:"saved"`
}

// series keys: access logs' requests and 5xx, error logs' messages
func reqKey(file string) string { return "r\x00" + file }
func errKey(file string) string { return "e\x00" + file }
func lineKeyOf(file string, l LineCount) string {
	return "l\x00" + file + "\x00" + l.Level + "\x00" + l.Message
}

// LoadSeries reads what an earlier run kept at path ("" keeps nothing).
// A missing or unreadable file starts afresh.
func LoadSeries(path string) *Series {
	s := &Series{path: path}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, s)
		}
	}
	if s.Prev == nil {
		s.Prev = map[string]uint64{}
	}
	if s.Rings == nil {
		s.Rings = map[string]*ring{}
	}
	return s
}

// Observe takes a reading made at now.
func (s *Series) Observe(rd Reading, now time.Time) {
	m := now.Unix() / 60
	if rd.Epoch != s.Epoch { // the helper restarted: its totals did too
		s.Epoch, s.Prev = rd.Epoch, map[string]uint64{}
	}
	prev := s.Prev
	s.Prev = map[string]uint64{}
	feed := func(key string, total uint64) {
		s.Prev[key] = total
		r := s.Rings[key]
		if r == nil {
			r = &ring{First: m, Head: m}
			s.Rings[key] = r
		}
		if p, ok := prev[key]; ok && total >= p {
			r.add(m, total-p, now)
		} else {
			r.add(m, 0, now)
		}
	}
	s.Files, s.Logs, s.Probs = s.Files[:0], s.Logs[:0], rd.Problems
	for _, a := range rd.Access {
		s.Files = append(s.Files, a.File)
		feed(reqKey(a.File), a.Requests)
		feed(errKey(a.File), a.Errors)
	}
	for _, e := range rd.Errors {
		s.Logs = append(s.Logs, e.File)
		for _, l := range e.Lines {
			feed(lineKeyOf(e.File, l), l.Count)
		}
	}
	for k, r := range s.Rings { // a day with nothing from it: forget it
		if _, live := s.Prev[k]; !live && r.Head < m-minutes {
			delete(s.Rings, k)
		}
	}
}

// Report is what the last reading says, as of now: per access log its last
// 15 minutes and the day before, and the error logs' messages of the last
// day. nil when no file matched and nothing went wrong.
func (s *Series) Report(now time.Time) *report.WebLogs {
	if len(s.Files)+len(s.Logs) == 0 && len(s.Probs) == 0 {
		return nil
	}
	m := now.Unix() / 60
	w := &report.WebLogs{At: now.UTC(), Sites: []report.WebSite{}, Lines: []report.WebLogLine{}}
	if len(s.Probs) > 0 {
		w.Error = s.Probs[0]
		if len(s.Probs) > 1 {
			w.Error += " (and " + strconv.Itoa(len(s.Probs)-1) + " more)"
		}
	}
	window := func(key string) (now, day, dayWatched int) {
		r := s.Rings[key]
		if r == nil {
			return 0, 0, 0
		}
		now, _ = r.sum(m-Window+1, m)
		day, dayWatched = r.sum(m-Window-Day+1, m-Window)
		return now, day, dayWatched
	}
	for _, f := range s.Files {
		req, day, watched := window(reqKey(f))
		errs, _, _ := window(errKey(f))
		w.Sites = append(w.Sites, report.WebSite{Name: Site(f), File: f, Requests: req, Errors: errs, RequestsDay: day, DayMinutes: watched})
	}
	logs := map[string]bool{}
	for _, f := range s.Logs {
		logs[f] = true
	}
	for k, r := range s.Rings {
		if k[0] != 'l' {
			continue
		}
		var file, level, msg string
		if parts := splitKey(k); len(parts) == 4 {
			file, level, msg = parts[1], parts[2], parts[3]
		}
		if !logs[file] {
			continue
		}
		n, _ := r.sum(m-Window+1, m)
		day, _ := r.sum(m-Window-Day+1, m-Window)
		if n+day == 0 {
			continue
		}
		w.Lines = append(w.Lines, report.WebLogLine{File: file, Level: level, Message: msg, Count: n, Day: day, Last: r.Last.UTC()})
	}
	sort.Slice(w.Lines, func(i, j int) bool {
		a, b := w.Lines[i], w.Lines[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if !a.Last.Equal(b.Last) {
			return a.Last.After(b.Last)
		}
		return a.File+a.Message < b.File+b.Message
	})
	if len(w.Lines) > 50 {
		w.Lines = w.Lines[:50]
	}
	return w
}

// Save keeps the series for the next run, at most every five minutes
// unless forced.
func (s *Series) Save(now time.Time, force bool) error {
	if s.path == "" || (!force && now.Sub(s.Saved) < 5*time.Minute) {
		return nil
	}
	s.Saved = now
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func splitKey(k string) []string {
	var out []string
	start := 0
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			out = append(out, k[start:i])
			start = i + 1
		}
	}
	return append(out, k[start:])
}
