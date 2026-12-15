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
// too and answers 10% with 5xx.
type autoFixture struct {
	srv  *Server
	f    *cloudflare.FakeRules
	snap cloudflare.Snapshot
	t    *cloudflare.Traffic
	site *report.WebSite
	now  time.Time
}

func newAutoFixture(t *testing.T, mode string) *autoFixture {
	now := time.Now()
	tr := &cloudflare.Traffic{Requests: 20000, Blocked: 300, BlockedDay: 96 * 300, RequestsDay: 96 * 1300,
		Hosts: []cloudflare.HostCount{{Host: "git.example.org", Count: 18000}}}
	snap := cloudflare.Snapshot{Checked: now, Zones: []cloudflare.Zone{{Name: "example.org", Traffic: tr}}}
	srv, f := mitServer(t, snap, func(m *cloudflare.Mitigation) { m.Auto = map[string]string{"example.org": mode} })
	a := &autoFixture{srv: srv, f: f, snap: snap, t: tr, now: now,
		site: &report.WebSite{Name: "git-example-org", File: "/var/log/nginx/git-example-org_access.log", Requests: 18000, Errors: 1800, RequestsDay: 96 * 900, DayMinutes: 24 * 60}}
	a.report(now)
	return a
}

// report has node1's agent send its web logs as they are now.
func (a *autoFixture) report(at time.Time) {
	a.srv.store.Put("node1", report.Report{WebLogs: &report.WebLogs{At: at, Sites: []report.WebSite{*a.site}}}, at)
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
	if !sig.Edge.Up || !sig.Origin.Up || !sig.Errors.Up || sig.Mode != "dry-run" {
		t.Fatalf("all three: %+v", sig)
	}
	if sig.Edge.Says != "19700 let through in 15 minutes, 20× usual, most for git.example.org" || sig.Origin.Says != "18000 requests in 15 minutes, 20× usual" || sig.Errors.Says != "10% answered 5xx (1800)" {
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
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "on"}, a.snap, a.srv.siteReadings(a.now)); !s.Errors.Up || s.Origin.Up {
		t.Fatalf("edge 5xx: %+v", s)
	}
	// A stale report doesn't count.
	a.site.Name, a.site.Errors = "git-example-org", 1800
	a.report(a.now)
	if s := a.srv.hostSignals(autoHost{"git.example.org", "example.org", "on"}, a.snap, a.srv.siteReadings(a.now.Add(webLogsFresh))); s.Origin.Up {
		t.Fatalf("stale: %+v", s)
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
	if body := get(h, "/api/v1/cloudflare", cookie).Body.String(); !strings.Contains(body, `"auto":{"mode":"dry-run","edge":{"up":true`) || !strings.Contains(body, `"agree_for_s":300`) {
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
