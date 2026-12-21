package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cairnobs/cairnobs/internal/cloudflare"
	"github.com/cairnobs/cairnobs/internal/report"
)

// autoFixture is a zone under a crawler: Cloudflare lets 20× the usual
// through, most for git.example.org, whose own access log on node1 surges
// too and answers 10% with 5xx. node1's CPU is cpu.
type autoFixture struct {
	srv  *Server
	f    *cloudflare.FakeRules
	snap cloudflare.Snapshot
	t    *cloudflare.Traffic
	site *report.WebSite
	cpu  float64
	now  time.Time
}

func newAutoFixture(t *testing.T, mode string, opts ...func(*cloudflare.Mitigation)) *autoFixture {
	now := time.Now()
	tr := &cloudflare.Traffic{Requests: 20000, Blocked: 300, BlockedDay: 96 * 300, RequestsDay: 96 * 1300,
		Hosts: []cloudflare.HostCount{{Host: "git.example.org", Count: 18000}}}
	snap := cloudflare.Snapshot{Checked: now, Zones: []cloudflare.Zone{{Name: "example.org", Traffic: tr}}}
	srv, f := mitServer(t, snap, func(m *cloudflare.Mitigation) {
		m.Auto = map[string]string{"example.org": mode}
		for _, o := range opts {
			o(m)
		}
	})
	a := &autoFixture{srv: srv, f: f, snap: snap, t: tr, now: now,
		site: &report.WebSite{Name: "git-example-org", File: "/var/log/nginx/git-example-org_access.log", Requests: 18000, Errors: 1800, RequestsDay: 96 * 900, DayMinutes: 24 * 60}}
	a.report(now)
	return a
}

// report has node1's agent send its web logs as they are now.
func (a *autoFixture) report(at time.Time) {
	a.srv.store.Put("node1", report.Report{CPU: a.cpu, WebLogs: &report.WebLogs{At: at, Sites: []report.WebSite{*a.site}}}, at)
}

// minute runs the lead's minute at now+d, after a fresh report.
func (a *autoFixture) minute(d time.Duration) []change {
	at := a.now.Add(d)
	a.report(at)
	return a.srv.autoChallenge(context.Background(), a.snap, at)
}

func actions(ch []change) string {
	var out []string
	for _, c := range ch {
		out = append(out, c.action)
	}
	return strings.Join(out, " | ")
}

func TestAutoSignals(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoDryRun)
	sig := a.srv.autoViews(a.snap, a.now)["git.example.org"]
	if !sig.Edge.Up || !sig.Origin.Up || !sig.Strain.Up || sig.Mode != "dry-run" {
		t.Fatalf("all three: %+v", sig)
	}
	if sig.Edge.Says != "19700 let through in 15 minutes, 20× usual, most for git.example.org" || sig.Origin.Says != "18000 requests in 15 minutes, 20× usual" || sig.Strain.Says != "10% answered 5xx (1800); node1's CPU 0%" {
		t.Fatalf("says: %+v", sig.autoSignals)
	}
	// www.example.org is in the zone but not the busiest, and has no log.
	if w := a.srv.autoViews(a.snap, a.now)["www.example.org"]; w.Edge.Up || w.Origin.Up || w.Origin.Says != "no agent sends www-example-org's access log" {
		t.Fatalf("www: %+v", w.autoSignals)
	}

	// A busy day: the surge without the failures.
	a.site.Errors = 10
	a.report(a.now)
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "on"}, a.snap, a.srv.siteReadings(a.now)); s.agree() || !s.Edge.Up || !s.Origin.Up {
		t.Fatalf("busy day: %+v", s)
	}
	// No agent's log, but Cloudflare sees the host failing: that counts for
	// the 5xx share, never for the origin's surge.
	a.site.Name = "elsewhere"
	a.report(a.now)
	a.t.Errors, a.t.ErrorHosts = 2000, []cloudflare.HostCount{{Host: "git.example.org", Count: 2000}}
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "on"}, a.snap, a.srv.siteReadings(a.now)); !s.Strain.Up || s.Origin.Up {
		t.Fatalf("edge 5xx: %+v", s)
	}
	// A stale report doesn't count.
	a.site.Name, a.site.Errors = "git-example-org", 1800
	a.report(a.now)
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "on"}, a.snap, a.srv.siteReadings(a.now.Add(webLogsFresh))); s.Origin.Up {
		t.Fatalf("stale: %+v", s)
	}
}

// A crawler on slow pages can keep the server pinned while every answer is
// a 200: a host that serves the site out of CPU counts as struggling.
func TestAutoBusyCPU(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoDryRun)
	a.site.Errors = 0
	signals := func(at time.Time) autoSignals {
		return a.srv.hostSignals(autoHost{"git.example.org", "example.org", "dry-run"}, a.snap, a.srv.siteReadings(at))
	}
	// Busy enough: the readings agree with no 5xx at all.
	for i := 0; i < recentPoints; i++ {
		a.cpu = 92
		a.report(a.now)
	}
	if s := signals(a.now); !s.agree() || s.Strain.Says != "node1's CPU 92% (busy from 85%), 0% answered 5xx" {
		t.Fatalf("busy: %+v", s)
	}
	// Not busy enough.
	for i := 0; i < recentPoints; i++ {
		a.cpu = 60
		a.report(a.now)
	}
	if s := signals(a.now); s.Strain.Up || s.Strain.Says != "0% answered 5xx; node1's CPU 60%" {
		t.Fatalf("60%%: %+v", s)
	}
	// One busy report in the last minute isn't the minute: 60, 60, 60, 99 is 70.
	a.cpu = 99
	a.report(a.now)
	if s := signals(a.now); s.Strain.Up {
		t.Fatalf("spike: %+v", s)
	}
	// Of the hosts that serve the site, the busiest counts.
	for i := 0; i < recentPoints; i++ {
		a.srv.store.Put("node2", report.Report{CPU: 97, WebLogs: &report.WebLogs{At: a.now, Sites: []report.WebSite{{Name: "git-example-org", Requests: 10, RequestsDay: 96 * 10, DayMinutes: 24 * 60}}}}, a.now)
	}
	if s := signals(a.now); !s.Strain.Up || !strings.HasPrefix(s.Strain.Says, "node2's CPU 97%") {
		t.Fatalf("two hosts: %+v", s)
	}
	// A busy host that doesn't serve the site doesn't count.
	a.srv.store.Remove("node2")
	a.srv.store.Put("node3", report.Report{CPU: 100}, a.now)
	if s := signals(a.now); s.Strain.Up {
		t.Fatalf("other host: %+v", s)
	}
	// Busy without the surges is a busy machine, not a crawler.
	for i := 0; i < recentPoints; i++ {
		a.cpu = 95
		a.report(a.now)
	}
	a.t.Requests, a.site.Requests = 1300, 900
	a.report(a.now)
	if s := signals(a.now); !s.Strain.Up || s.Edge.Up || s.Origin.Up || s.agree() {
		t.Fatalf("no surge: %+v", s)
	}
	// In the dry run it records why after agree_for, like the 5xx share.
	a.t.Requests, a.site.Requests = 20000, 18000
	a.minute(0)
	ch := a.minute(5 * time.Minute)
	if actions(ch) != "dry run: would have put a Cloudflare challenge on" || !strings.HasSuffix(ch[0].detail, "node1's CPU 95% (busy from 85%), 0% answered 5xx") {
		t.Fatalf("dry run: %+v", ch)
	}
}

// busy_cpu: 100 leaves only the 5xx share.
func TestAutoBusyCPUOff(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoDryRun, func(m *cloudflare.Mitigation) { m.BusyCPU = 100 })
	a.site.Errors, a.cpu = 0, 100
	for i := 0; i < recentPoints; i++ {
		a.report(a.now)
	}
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "dry-run"}, a.snap, a.srv.siteReadings(a.now)); s.Strain.Up {
		t.Fatalf("off: %+v", s)
	}
}

// A site that can't use its whole server (a capped container) sets its own
// busy_cpu, and the page says so.
func TestAutoBusyCPUPerHost(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoDryRun, func(m *cloudflare.Mitigation) {
		c := m.Hosts["git.example.org"]
		c.BusyCPU = 45
		m.Hosts["git.example.org"] = c
	})
	a.site.Errors, a.cpu = 0, 60
	for i := 0; i < recentPoints; i++ {
		a.report(a.now)
	}
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "dry-run"}, a.snap, a.srv.siteReadings(a.now)); !s.Strain.Up || s.Strain.Says != "node1's CPU 60% (busy from 45%), 0% answered 5xx" {
		t.Fatalf("own busy_cpu: %+v", s)
	}
	h := a.srv.Handler()
	cookie := post(h, "/auth/dev", "", nil, map[string]string{"X-Beacon": "1"}).Result().Cookies()[0]
	if body := get(h, "/api/v1/cloudflare", cookie).Body.String(); !strings.Contains(body, `"busy_cpu":45`) || !strings.Contains(body, `"busy_cpu":85`) {
		t.Fatalf("page: %s", body)
	}
}

func TestAutoDryRun(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoDryRun)
	// Agreeing, but not for agree_for (5m) yet.
	if ch := a.minute(0); len(ch) != 0 {
		t.Fatalf("at once: %+v", ch)
	}
	if ch := a.minute(4 * time.Minute); len(ch) != 0 {
		t.Fatalf("4m: %+v", ch)
	}
	ch := a.minute(5 * time.Minute)
	if actions(ch) != "dry run: would have put a Cloudflare challenge on" || !strings.HasPrefix(ch[0].detail, "git.example.org: Cloudflare: 19700 let through") {
		t.Fatalf("5m: %+v", ch)
	}
	// Once an episode, and nothing changes in Cloudflare.
	if ch := a.minute(6 * time.Minute); len(ch) != 0 {
		t.Fatalf("again: %+v", ch)
	}
	if a.f.Rule("z1", cloudflare.RuleRef) != nil || a.srv.mit.active("example.org", "") != nil {
		t.Fatal("a dry run put a rule on")
	}
	v := a.srv.autoViews(a.snap, a.now)["git.example.org"]
	if v.Fired == nil || v.Last == nil || !strings.Contains(v.LastWhy, "10% answered 5xx") {
		t.Fatalf("page: %+v", v.autoState)
	}
	// The page carries it.
	h := a.srv.Handler()
	cookie := post(h, "/auth/dev", "", nil, map[string]string{"X-Beacon": "1"}).Result().Cookies()[0]
	if body := get(h, "/api/v1/cloudflare", cookie).Body.String(); !strings.Contains(body, `"auto":{"mode":"dry-run","edge":{"up":true`) || !strings.Contains(body, `"agree_for_s":300`) || !strings.Contains(body, `"busy_cpu":85`) || !strings.Contains(body, `"strain":{"up":true`) {
		t.Fatalf("page: %s", body)
	}
	// The episode ends: said once, and the last one stays on the page.
	a.site.Errors = 0
	if ch := a.minute(40 * time.Minute); actions(ch) != "dry run: Cloudflare challenge would no longer be called for" || ch[0].detail != "git.example.org: the readings stopped agreeing after 40m" {
		t.Fatalf("ended: %+v", ch)
	}
	if v := a.srv.autoViews(a.snap, a.now)["git.example.org"]; v.Fired != nil || v.AgreeSince != nil || v.Last == nil {
		t.Fatalf("after: %+v", v.autoState)
	}
	// A blip that ends before agree_for records nothing.
	a.site.Errors = 1800
	a.minute(50 * time.Minute)
	a.site.Errors = 0
	if ch := a.minute(52 * time.Minute); len(ch) != 0 {
		t.Fatalf("blip: %+v", ch)
	}
}

func TestAutoOn(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoOn)
	a.minute(0)
	ch := a.minute(5 * time.Minute)
	if actions(ch) != "put a Cloudflare challenge on" || !strings.Contains(ch[0].detail, "by itself: Cloudflare:") {
		t.Fatalf("on: %+v", ch)
	}
	r := a.f.Rule("z1", cloudflare.RuleRef)
	if r == nil || r.Action != "managed_challenge" || !strings.Contains(r.Description, "hosts git.example.org") {
		t.Fatalf("rule: %+v", r)
	}
	conds := a.srv.challengeConditions(a.now)
	if len(conds) != 1 || !strings.Contains(conds[0].Detail, "It went on git.example.org by itself (Cloudflare:") {
		t.Fatalf("alert: %+v", conds)
	}
	// Still agreeing: nothing more (renewal is tend's).
	if ch := a.minute(10 * time.Minute); len(ch) != 0 {
		t.Fatalf("again: %+v", ch)
	}

	// An admin takes it down: held off while traffic stays high.
	h := a.srv.Handler()
	cookie := post(h, "/auth/dev", "", nil, map[string]string{"X-Beacon": "1"}).Result().Cookies()[0]
	req := httptest.NewRequest("DELETE", "/api/v1/cloudflare/challenge/git.example.org", nil)
	req.Header.Set("X-Beacon", "1")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || a.f.Rule("z1", cloudflare.RuleRef) != nil {
		t.Fatalf("take down: %d %s", rec.Code, rec.Body)
	}
	for _, d := range []time.Duration{11, 20, 60} {
		if ch := a.minute(d * time.Minute); len(ch) != 0 || a.f.Rule("z1", cloudflare.RuleRef) != nil {
			t.Fatalf("held at %dm: %+v", d, ch)
		}
	}
	if v := a.srv.autoViews(a.snap, a.now)["git.example.org"]; v.Held == nil {
		t.Fatalf("page: %+v", v)
	}
	// Traffic back to normal lifts the hold; the next attack counts again.
	a.t.Requests, a.site.Requests, a.site.Errors = 1300, 900, 0
	if ch := a.minute(70 * time.Minute); actions(ch) != "lifted the hold on the automatic Cloudflare challenge" {
		t.Fatalf("lift: %+v", ch)
	}
	a.t.Requests, a.site.Requests, a.site.Errors = 20000, 18000, 1800
	a.minute(80 * time.Minute)
	if ch := a.minute(85 * time.Minute); actions(ch) != "put a Cloudflare challenge on" {
		t.Fatalf("next attack: %+v", ch)
	}
}

func TestAutoHeldClearedByAdmin(t *testing.T) {
	a := newAutoFixture(t, cloudflare.AutoOn)
	a.srv.setHeld("git.example.org", a.now)
	h := a.srv.Handler()
	cookie := post(h, "/auth/dev", "", nil, map[string]string{"X-Beacon": "1"}).Result().Cookies()[0]
	if rec := postCookie(h, "/api/v1/cloudflare/challenge/git.example.org", cookie); rec.Code != 200 || a.srv.held("git.example.org") != nil {
		t.Fatalf("admin on: %d, held %v", rec.Code, a.srv.held("git.example.org"))
	}
}

func TestAutoCheck(t *testing.T) {
	base := func() cloudflare.Mitigation {
		return cloudflare.Mitigation{TokenFile: "x", Lasts: time.Hour, Most: 2 * time.Hour, Hosts: map[string]cloudflare.MitigationHost{"git.example.org": {}}}
	}
	for v, ok := range map[string]bool{"off": true, "dry-run": true, "on": true, "yes": false, "dryrun": false} {
		m := base()
		m.Auto = map[string]string{"example.org": v}
		if err := m.Check(); (err == nil) != ok {
			t.Errorf("auto %q: %v", v, err)
		}
	}
	m := base()
	m.Auto = map[string]string{"other.org": "on"}
	if err := m.Check(); err == nil || !strings.Contains(err.Error(), "no listed host is in zone other.org") {
		t.Errorf("zone without hosts: %v", err)
	}
	if got := m.SiteOf("git.example.org"); got != "git-example-org" {
		t.Errorf("site: %s", got)
	}
	m.Hosts["git.example.org"] = cloudflare.MitigationHost{Site: "gitea"}
	if got := m.SiteOf("git.example.org"); got != "gitea" || m.AutoMode("example.org") != "off" {
		t.Errorf("site setting: %s, mode %s", got, m.AutoMode("example.org"))
	}
}
