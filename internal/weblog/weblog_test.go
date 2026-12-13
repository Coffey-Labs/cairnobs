package weblog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatus(t *testing.T) {
	for line, want := range map[string]int{
		`192.0.2.7 - - [13/Dec/2026:17:01:02 +0100] "GET /a/b/issues?q=x HTTP/1.1" 500 1234 "-" "Mozilla/5.0"`: 500,
		`2001:db8::7 - - [13/Dec/2026:17:01:02 +0100] "GET / HTTP/2.0" 200 5 "-" "x"` + "\n":                   200,
		`192.0.2.7 - - [13/Dec/2026:17:01:02 +0100] "-" 400 0 "-" "-"`:                                         400,
		`192.0.2.7 - - [13/Dec/2026:17:01:02 +0100] "GET / HTTP/1.1" 5000 1 "-" "-"`:                           0,
		`{"status":502}`: 0,
		`no quotes here`: 0,
	} {
		if got := Status([]byte(line)); got != want {
			t.Errorf("%q: %d, want %d", line, got, want)
		}
	}
}

func TestErrorLine(t *testing.T) {
	for _, c := range []struct{ line, level, msg string }{
		{`2026/12/13 17:05:01 [alert] 1234#1234: *987 768 worker_connections are not enough while connecting to upstream, client: 192.0.2.7, server: git.example.org, request: "GET / HTTP/1.1"`,
			"alert", "768 worker_connections are not enough while connecting to upstream"},
		{`2026/12/13 17:05:01 [crit] 12#12: *3 connect() to 127.0.0.1:8124 failed (111: Connection refused) while connecting to upstream, client: 2001:db8::1`,
			"crit", "connect() to <addr> failed (111: Connection refused) while connecting to upstream"},
		{`2026/12/13 17:05:01 [emerg] 77#77: socket() failed (24: Too many open files)`, "emerg", "socket() failed (24: Too many open files)"},
		{`2026/12/13 17:05:01 [error] 12#12: *3 open() "/srv/www/x" failed (2: No such file or directory), client: 192.0.2.7`,
			"error", `open() "/srv/www/x" failed (2: No such file or directory)`},
		{`[Sun Dec 13 17:05:01.123456 2026] [mpm_event:error] [pid 9:tid 10] AH00484: server reached MaxRequestWorkers setting, consider raising the MaxRequestWorkers setting`,
			"error", "AH00484: server reached MaxRequestWorkers setting, consider raising the MaxRequestWorkers setting"},
		{`[Sun Dec 13 17:05:01.123456 2026] [core:alert] [pid 9] [client [2001:db8::5]:4433] AH00126: Invalid URI in request, referer: https://x.example/`,
			"alert", "AH00126: Invalid URI in request"},
	} {
		level, msg, ok := ErrorLine([]byte(c.line))
		if !ok || level != c.level || msg != c.msg {
			t.Errorf("%q:\n got %v %q %q\nwant %q %q", c.line, ok, level, msg, c.level, c.msg)
		}
	}
	if _, _, ok := ErrorLine([]byte("just text\n")); ok {
		t.Error("a line with no level")
	}
	if !Serious("crit") || !Serious("alert") || !Serious("emerg") || Serious("error") || Serious("warn") || Serious("nonsense") {
		t.Error("Serious")
	}
}

func TestSiteAndServer(t *testing.T) {
	for p, want := range map[string]string{
		"/var/log/nginx/git-example-org_access.log": "git-example-org",
		"/var/log/nginx/access.log":                 "default",
		"/var/log/apache2/shop.access.log":          "shop",
		"/var/log/httpd/access_log":                 "default",
		"/var/log/httpd/ssl_access_log":             "ssl",
		"/srv/logs/requests.log":                    "requests",
	} {
		if got := Site(p); got != want {
			t.Errorf("Site(%s) = %q, want %q", p, got, want)
		}
	}
	if Server("/var/log/nginx/error.log") != "nginx" || Server("/var/log/httpd/error_log") != "Apache" || Server("/srv/x/err.log") != "err.log" {
		t.Error("Server")
	}
}

func TestConfig(t *testing.T) {
	var none *Config
	if len(none.AccessGlobs()) != 3 || none.Off() {
		t.Fatal("absent config: the defaults")
	}
	empty := []string{}
	if !(&Config{Access: &empty, Errors: &empty}).Off() {
		t.Fatal("both [] is off")
	}
	rel := []string{"logs/*.log"}
	if err := (&Config{Access: &rel}).Validate(); err == nil {
		t.Fatal("relative glob accepted")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "agent.yaml")
	os.WriteFile(p, []byte("server: https://x:8461\nweb_logs:\n  access: [/srv/a/*.log]\n"), 0o600)
	c, err := ReadConfig(p)
	if err != nil || len(c.AccessGlobs()) != 1 || c.AccessGlobs()[0] != "/srv/a/*.log" || len(c.ErrorGlobs()) != 3 {
		t.Fatalf("ReadConfig: %+v %v", c, err)
	}
}

func appendTo(t *testing.T, p string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l); err != nil {
			t.Fatal(err)
		}
	}
}

func access(status int) string {
	return fmt.Sprintf(`192.0.2.7 - - [13/Dec/2026:17:01:02 +0100] "GET / HTTP/1.1" %d 5 "-" "x"`+"\n", status)
}

func TestTailer(t *testing.T) {
	dir := t.TempDir()
	acc, errl := filepath.Join(dir, "site_access.log"), filepath.Join(dir, "error.log")
	appendTo(t, acc, access(200), access(200)) // there before: not counted
	appendTo(t, errl, "2026/12/13 17:00:00 [alert] 1#1: old news\n")
	a, e := []string{filepath.Join(dir, "*access.log")}, []string{filepath.Join(dir, "*error.log")}
	cfg := Config{Access: &a, Errors: &e}
	tl := NewTailer()
	r := tl.Read(cfg)
	if len(r.Access) != 1 || r.Access[0].Requests != 0 || len(r.Errors) != 1 || len(r.Errors[0].Lines) != 0 {
		t.Fatalf("first read counts nothing: %+v", r)
	}
	// three requests, one 502, and half a line
	appendTo(t, acc, access(200), access(502), access(301), `192.0.2.7 - - [13/Dec/2026:17:01:02 +0100] "GET / HT`)
	appendTo(t, errl,
		"2026/12/13 17:05:01 [alert] 1#1: *9 768 worker_connections are not enough while connecting to upstream, client: 192.0.2.1\n",
		"2026/12/13 17:05:02 [alert] 1#1: *10 768 worker_connections are not enough while connecting to upstream, client: 192.0.2.2\n",
		"2026/12/13 17:05:03 [error] 1#1: *11 not counted\n")
	r = tl.Read(cfg)
	if c := r.Access[0]; c.Requests != 3 || c.Errors != 1 {
		t.Fatalf("access: %+v", c)
	}
	if l := r.Errors[0].Lines; len(l) != 1 || l[0].Count != 2 || l[0].Level != "alert" {
		t.Fatalf("error lines: %+v", l)
	}
	// the half line finishes; then the file is rotated and a new one started
	appendTo(t, acc, "TP/1.1\" 503 5 \"-\" \"x\"\n")
	r = tl.Read(cfg)
	if c := r.Access[0]; c.Requests != 4 || c.Errors != 2 {
		t.Fatalf("finished line: %+v", c)
	}
	os.Rename(acc, acc+".1")
	appendTo(t, acc, access(200))
	r = tl.Read(cfg)
	if c := r.Access[0]; c.Requests != 5 || c.Errors != 2 {
		t.Fatalf("after rotation, the new file from its start: %+v", c)
	}
	// copytruncate: shorter than where it was read to
	os.Truncate(acc, 0)
	tl.Read(cfg)
	appendTo(t, acc, access(500))
	r = tl.Read(cfg)
	if c := r.Access[0]; c.Requests != 6 || c.Errors != 3 {
		t.Fatalf("after truncation: %+v", c)
	}
	// a burst bigger than MaxRead: only the last part is read, from a whole line
	tl.MaxRead = int64(len(access(200)))*10 + 7
	for i := 0; i < 100; i++ {
		appendTo(t, acc, access(200))
	}
	r = tl.Read(cfg)
	if c := r.Access[0]; c.Requests != 6+10 || c.Skipped == 0 {
		t.Fatalf("burst: %+v", c)
	}
	// a file that goes away is forgotten
	os.Remove(errl)
	if r = tl.Read(cfg); len(r.Errors) != 0 || r.Epoch == 0 {
		t.Fatalf("gone: %+v", r)
	}
}

func TestTailerCapsMessages(t *testing.T) {
	dir := t.TempDir()
	errl := filepath.Join(dir, "error.log")
	appendTo(t, errl)
	none, e := []string{}, []string{errl}
	cfg := Config{Access: &none, Errors: &e}
	tl := NewTailer()
	tl.Read(cfg)
	for i := 0; i < MaxMessages+10; i++ {
		appendTo(t, errl, fmt.Sprintf("2026/12/13 17:05:01 [crit] 1#1: message %d\n", i))
	}
	r := tl.Read(cfg)
	lines := r.Errors[0].Lines
	if len(lines) != MaxMessages+1 {
		t.Fatalf("%d messages kept", len(lines))
	}
	var other uint64
	for _, l := range lines {
		if l.Message == "(other messages)" {
			other = l.Count
		}
	}
	if other != 10 {
		t.Fatalf("other messages: %d", other)
	}
}

func TestSeries(t *testing.T) {
	file, errFile := "/var/log/nginx/git_access.log", "/var/log/nginx/error.log"
	reading := func(epoch int64, req, errs, alerts uint64) Reading {
		return Reading{Epoch: epoch, Access: []AccessCount{{File: file, Requests: req, Errors: errs}},
			Errors: []ErrorCount{{File: errFile, Lines: []LineCount{{Level: "alert", Message: "worker_connections are not enough", Count: alerts}}}}}
	}
	path := filepath.Join(t.TempDir(), "web-logs.json")
	s := LoadSeries(path)
	start := time.Date(2026, 12, 12, 0, 0, 30, 0, time.UTC)
	// a day at 100 requests a minute
	var total uint64
	for m := 0; m <= Day; m++ {
		if m > 0 {
			total += 100
		}
		s.Observe(reading(1, total, 0, 0), start.Add(time.Duration(m)*time.Minute))
	}
	now := start.Add(Day * time.Minute)
	if err := s.Save(now, true); err != nil {
		t.Fatal(err)
	}
	// the agent restarts; the helper doesn't
	s = LoadSeries(path)
	// then 15 minutes at 3000 a minute, a third of them 5xx, and alerts
	var errs, alerts uint64
	for m := 1; m <= Window; m++ {
		total, errs, alerts = total+3000, errs+1000, alerts+50
		s.Observe(reading(1, total, errs, alerts), now.Add(time.Duration(m)*time.Minute))
	}
	end := now.Add(Window * time.Minute)
	w := s.Report(end)
	if w == nil || len(w.Sites) != 1 {
		t.Fatalf("report: %+v", w)
	}
	site := w.Sites[0]
	if site.Name != "git" || site.Requests != 45000 || site.Errors != 15000 || site.DayMinutes != Day || site.RequestsDay < 140000 || site.RequestsDay > 144000 {
		t.Fatalf("site: %+v", site)
	}
	if len(w.Lines) != 1 || w.Lines[0].Count != 750 || w.Lines[0].Level != "alert" || w.Lines[0].File != errFile {
		t.Fatalf("lines: %+v", w.Lines)
	}
	// the helper restarts: its totals start again, and that isn't a drop
	s.Observe(reading(2, 10, 0, 0), end.Add(time.Minute))
	s.Observe(reading(2, 30, 0, 0), end.Add(2*time.Minute))
	if w := s.Report(end.Add(2 * time.Minute)); w.Sites[0].Requests != 45000-2*3000+20 {
		t.Fatalf("after the helper restarted: %+v", w.Sites[0])
	}
	// nothing found anywhere: no report
	if w := LoadSeries("").Report(end); w != nil {
		t.Fatalf("nothing to say: %+v", w)
	}
	s.Observe(Reading{Epoch: 2, Problems: []string{"a: permission denied", "b: permission denied"}}, end.Add(3*time.Minute))
	if w := s.Report(end.Add(3 * time.Minute)); w == nil || !strings.Contains(w.Error, "a: permission denied (and 1 more)") || len(w.Sites) != 0 {
		t.Fatalf("problems: %+v", w)
	}
}

func TestThresholdDefaults(t *testing.T) {
	th := Thresholds{SurgeFactor: 8}.WithDefaults()
	if th.SurgeMin != 3000 || th.SurgeFactor != 8 || th.ErrorMin != 50 || th.ErrorCritPct != 25 || th.CritMin != 50 || th.AlertCritical != 100 {
		t.Fatalf("%+v", th)
	}
}
