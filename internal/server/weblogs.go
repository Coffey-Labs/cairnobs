package server

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"unicode/utf8"

	"time"

	"github.com/cairnobs/cairnobs/internal/report"
	"github.com/cairnobs/cairnobs/internal/weblog"
)

// webLogsFresh is how long a host's web log reading counts: agents send
// one a minute.
const webLogsFresh = 5 * time.Minute

// webLogConditions judge a host's web server logs (docs/formats.md, Web
// server logs). They say what the origin itself saw, which is the cause
// when a site behind a CDN fails: a flood of requests to one site, its 5xx
// share, or the server saying it ran out of something (nginx's
// "worker_connections are not enough", Apache's MaxRequestWorkers).
func webLogConditions(host string, w *report.WebLogs, th weblog.Thresholds) []Condition {
	th = th.WithDefaults()
	href := "/hosts/" + host + "#web-logs"
	var out []Condition
	for _, s := range w.Sites {
		if s.Requests > 0 && s.Errors >= th.ErrorMin {
			pct := 100 * float64(s.Errors) / float64(s.Requests)
			sev := ""
			switch {
			case pct >= th.ErrorCritPct:
				sev = "critical"
			case pct >= th.ErrorWarnPct:
				sev = "warning"
			}
			if sev != "" {
				out = append(out, Condition{Key: "weblog/" + host + "/errors/" + s.File, Severity: sev,
					Title:  fmt.Sprintf("%s on %s: %.0f%% of requests failing", s.Name, host, pct),
					Detail: fmt.Sprintf("%d of %d requests in the last 15 minutes were answered with a server error (%s).", s.Errors, s.Requests, s.File),
					Href:   href})
			}
		}
		if s.DayMinutes >= weblog.BaselineMinutes && s.Requests >= th.SurgeMin {
			usual := float64(s.RequestsDay) / (float64(s.DayMinutes) / weblog.Window)
			if usual > 0 && float64(s.Requests) >= th.SurgeFactor*usual {
				out = append(out, Condition{Key: "weblog/" + host + "/surge/" + s.File, Severity: "warning",
					Title: fmt.Sprintf("Traffic to %s on %s is %s usual", s.Name, host, times(float64(s.Requests)/usual)),
					Detail: fmt.Sprintf("%d requests in the last 15 minutes; usually about %.0f (%s). A crawler, an attack or a sudden audience.",
						s.Requests, usual, s.File),
					Href: href})
			}
		}
	}
	for _, l := range w.Lines {
		sev := ""
		switch l.Level {
		case "emerg":
			if l.Count > 0 {
				sev = "critical"
			}
		case "alert":
			switch {
			case l.Count >= th.AlertCritical:
				sev = "critical"
			case l.Count > 0:
				sev = "warning"
			}
		case "crit":
			if l.Count >= th.CritMin {
				sev = "warning"
			}
		}
		if sev == "" {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(l.Message))
		msg := l.Message
		if utf8.RuneCountInString(msg) > 100 {
			msg = string([]rune(msg)[:99]) + "…"
		}
		out = append(out, Condition{Key: "weblog/" + host + "/log/" + l.File + "/" + l.Level + "/" + strconv.FormatUint(uint64(h.Sum32()), 16),
			Severity: sev,
			Title:    fmt.Sprintf("%s on %s: %s", weblog.Server(l.File), host, msg),
			Detail:   fmt.Sprintf("Logged at %s %s in the last 15 minutes (%s).", l.Level, plural(l.Count, "time", "times"), l.File),
			Href:     href})
	}
	return out
}
