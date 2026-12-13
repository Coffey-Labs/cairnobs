package server

import (
	"strings"
	"testing"
	"time"

	"github.com/cairnobs/cairnobs/internal/report"
	"github.com/cairnobs/cairnobs/internal/weblog"
)

func TestWebLogConditions(t *testing.T) {
	site := func(name string, req, errs, day, watched int) report.WebSite {
		return report.WebSite{Name: name, File: "/var/log/nginx/" + name + "_access.log", Requests: req, Errors: errs, RequestsDay: day, DayMinutes: watched}
	}
	line := func(level, msg string, n int) report.WebLogLine {
		return report.WebLogLine{File: "/var/log/nginx/error.log", Level: level, Message: msg, Count: n, Day: n, Last: time.Now()}
	}
	w := &report.WebLogs{At: time.Now(), Sites: []report.WebSite{
		site("quiet", 100, 40, 9600, 1440),      // 40% but under error_min
		site("warn", 2000, 120, 192000, 1440),   // 6%
		site("down", 9000, 8500, 96*1000, 1440), // 94%, and 9× usual: both
		site("busy", 4000, 0, 96*1000, 1440),    // 4×: not a surge
		site("new", 50000, 0, 10, 300),          // under six hours watched: no baseline yet
		site("half", 6000, 0, 48*1000/2, 720),   // half a day watched at 500 per 15 min: 12×
		site("small", 2000, 0, 96, 1440),        // 2000× but under surge_min
	}, Lines: []report.WebLogLine{
		line("alert", "768 worker_connections are not enough while connecting to upstream", 2800),
		line("alert", "something once", 1),
		line("alert", "only yesterday", 0),
		line("crit", "connect() to <addr> failed (111: Connection refused) while connecting to upstream", 12), // a deploy's few
		line("crit", "SSL_do_handshake() failed", 60),
		line("emerg", "socket() failed (24: Too many open files)", 1),
	}}
	conds := webLogConditions("node1", w, weblog.Thresholds{})
	want := "warning:weblog/node1/errors//var/log/nginx/warn_access.log" +
		" critical:weblog/node1/errors//var/log/nginx/down_access.log warning:weblog/node1/surge//var/log/nginx/down_access.log" +
		" warning:weblog/node1/surge//var/log/nginx/half_access.log"
	if got := keys(conds[:4]); got != want {
		t.Fatalf("sites:\n got  %s\n want %s", got, want)
	}
	var sev []string
	for _, c := range conds[4:] {
		sev = append(sev, c.Severity+" "+c.Title)
	}
	if got := strings.Join(sev, " | "); got != "critical nginx on node1: 768 worker_connections are not enough while connecting to upstream"+
		" | warning nginx on node1: something once | warning nginx on node1: SSL_do_handshake() failed"+
		" | critical nginx on node1: socket() failed (24: Too many open files)" {
		t.Fatalf("lines: %s", got)
	}
	if c := conds[2]; c.Title != "Traffic to down on node1 is 9× usual" || !strings.Contains(c.Detail, "usually about 1000") || c.Href != "/hosts/node1#web-logs" {
		t.Fatalf("surge: %+v", c)
	}
	if c := conds[1]; c.Title != "down on node1: 94% of requests failing" {
		t.Fatalf("errors: %+v", c)
	}
	if c := conds[4]; !strings.Contains(c.Detail, "Logged at alert 2800 times in the last 15 minutes") {
		t.Fatalf("line detail: %+v", c)
	}
	// the same message keeps its key from one minute to the next
	if again := webLogConditions("node1", w, weblog.Thresholds{}); again[4].Key != conds[4].Key || !strings.HasPrefix(conds[4].Key, "weblog/node1/log//var/log/nginx/error.log/alert/") {
		t.Fatalf("keys: %s %s", again[4].Key, conds[4].Key)
	}
	// thresholds from obs-beacond.yaml
	if got := webLogConditions("node1", &report.WebLogs{Lines: []report.WebLogLine{line("crit", "x", 12)}}, weblog.Thresholds{CritMin: 10}); len(got) != 1 {
		t.Fatalf("crit_min 10: %+v", got)
	}
}

// A host's web logs: kept between the reports that don't carry them, shown
// on the host, judged, and dropped when they stop coming.
func TestWebLogsOnHost(t *testing.T) {
	srv, _ := checkServer(t)
	now := time.Now()
	r := results(now)
	r.WebLogs = &report.WebLogs{At: now, Sites: []report.WebSite{{Name: "git", File: "/var/log/nginx/git_access.log", Requests: 9000, Errors: 8500, RequestsDay: 96 * 1000, DayMinutes: 1440}},
		Lines: []report.WebLogLine{}}
	srv.store.Put("win1", r, now)
	srv.store.Put("win1", results(now.Add(time.Second)), now.Add(time.Second))
	hosts, conds := srv.view(now)
	var mine []string
	for _, c := range conds {
		if strings.HasPrefix(c.Key, "weblog/") {
			mine = append(mine, c.Severity+":"+c.Key+":"+c.Host)
		}
	}
	if strings.Join(mine, " ") != "critical:weblog/win1/errors//var/log/nginx/git_access.log:win1 warning:weblog/win1/surge//var/log/nginx/git_access.log:win1" {
		t.Errorf("conditions: %v", mine)
	}
	for _, h := range hosts {
		if h.Name == "win1" && (h.WebLogs == nil || len(h.WebLogs.Sites) != 1) {
			t.Errorf("host view: %+v", h.WebLogs)
		}
	}
	r.WebLogs.At = now.Add(-10 * time.Minute)
	srv.store.Put("win1", r, now)
	hosts, _ = srv.view(now)
	for _, h := range hosts {
		if h.Name == "win1" && h.WebLogs != nil {
			t.Error("kept a stale read")
		}
	}
}
