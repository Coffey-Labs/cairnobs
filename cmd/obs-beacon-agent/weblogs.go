package main

import (
	"context"
	"time"

	"github.com/cairnobs/cairnobs/internal/report"
)

// readWebLogs asks the helper what the web server logs gained, adds it to
// the minutes, and once a minute says what they show (nil in between, and
// where no log is found).
func (a *agent) readWebLogs(ctx context.Context, now time.Time) *report.WebLogs {
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	rd, err := a.docker.WebLogs(rctx)
	cancel()
	if err == nil {
		a.weblogs.Observe(rd, now)
		if err := a.weblogs.Save(now, false); err != nil {
			a.once("weblogs-save:"+err.Error(), "web logs: keeping the minutes: %v", err)
		}
	} else {
		a.once("weblogs:"+err.Error(), "web logs: %v", err)
	}
	if now.Sub(a.weblogsAt) < time.Minute {
		return nil
	}
	a.weblogsAt = now
	if err != nil {
		return &report.WebLogs{At: now.UTC(), Sites: []report.WebSite{}, Lines: []report.WebLogLine{}, Error: err.Error()}
	}
	return a.weblogs.Report(now)
}
