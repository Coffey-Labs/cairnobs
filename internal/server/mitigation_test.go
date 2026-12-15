package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cairnobs/cairnobs/internal/cloudflare"
)

// mitServer is cfServer with a mitigation set up against a fake Cloudflare.
func mitServer(t *testing.T, s cloudflare.Snapshot, set ...func(*cloudflare.Mitigation)) (*Server, *cloudflare.FakeRules) {
	t.Helper()
	srv, _ := testServer(t, true)
	dir := t.TempDir()
	ro, rw := filepath.Join(dir, "ro"), filepath.Join(dir, "rw")
	_ = os.WriteFile(ro, []byte("read-token"), 0o600)
	_ = os.WriteFile(rw, []byte("waf-token"), 0o600)
	f := &cloudflare.FakeRules{Token: "waf-token", Zones: map[string]string{"example.org": "z1"},
		Rules: map[string][]cloudflare.FakeRule{"z1": {{ID: "theirs", Action: "block", Expression: "ip.src eq 192.0.2.1", Enabled: true}}}}
	fake := httptest.NewServer(f)
	t.Cleanup(fake.Close)
	m := &cloudflare.Mitigation{TokenFile: rw,
		Hosts: map[string]cloudflare.MitigationHost{"git.example.org": {Never: []string{"/api/", ".git/"}}, "www.example.org": {}}}
	for _, f := range set {
		f(m)
	}
	w, err := cloudflare.New(cloudflare.Config{TokenFile: ro, API: fake.URL, Mitigation: m})
	if err != nil {
		t.Fatal(err)
	}
	w.Set(s)
	srv.cf, srv.mit = w, newMitigator(w.Editor())
	return srv, f
}

func TestChallengeLifecycle(t *testing.T) {
	now := time.Now()
	attack := &cloudflare.Traffic{Requests: 20000, Blocked: 300, BlockedDay: 96 * 300, RequestsDay: 96 * 1000,
		Hosts: []cloudflare.HostCount{{Host: "git.example.org", Count: 18000}}}
	snap := cloudflare.Snapshot{Checked: now, Zones: []cloudflare.Zone{{Name: "example.org", Traffic: attack}}}
	srv, f := mitServer(t, snap)
	h := srv.Handler()
	cookie := post(h, "/auth/dev", "", nil, map[string]string{"X-Beacon": "1"}).Result().Cookies()[0]

	// The surge alert offers it, and the page lists it as offered.
	conds := srv.cloudflareConditions(now)
	if keys(conds) != "warning:cloudflare/surge/example.org" || !strings.HasSuffix(conds[0].Detail, "Cairn OBS can put a Managed Challenge on git.example.org from the Cloudflare page.") {
		t.Fatalf("offer: %s %+v", keys(conds), conds)
	}
	if body := get(h, "/api/v1/cloudflare", cookie).Body.String(); !strings.Contains(body, `"host":"git.example.org","zone":"example.org","paths":[],"never":["/api/",".git/","/.well-known/"],"on":false,"offered":true`) {
		t.Fatalf("page: %s", body)
	}

	// An admin puts it on.
	if rec := postCookie(h, "/api/v1/cloudflare/challenge/git.example.org", cookie); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"on":true`) {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	r := f.Rule("z1", cloudflare.RuleRef)
	if r == nil || r.Action != "managed_challenge" || !strings.Contains(r.Description, "usual 300; hosts git.example.org") {
		t.Fatalf("rule: %+v", r)
	}
	if rec := postCookie(h, "/api/v1/cloudflare/challenge/nope.example.org", cookie); rec.Code != 404 {
		t.Fatalf("unlisted host: %d", rec.Code)
	}
	conds = srv.cloudflareConditions(now)
	if got := keys(conds); got != "warning:cloudflare/surge/example.org warning:cloudflare/challenge/example.org" {
		t.Fatalf("on: %s", got)
	}
	if c := conds[1]; c.Title != "Cairn OBS is challenging visitors to git.example.org" || strings.Contains(conds[0].Detail, "can put") {
		t.Fatalf("on: %+v / %+v", c, conds[0])
	}

	// Under attack the blocks climb; its own alert covers them, so the
	// generic "blocking a lot" one stays quiet.
	attack.Blocked = 9000
	srv.cf.Set(snap)
	ctx := context.Background()
	cfg := srv.cf.Config()
	if ch := srv.mit.tend(ctx, snap, cfg, now.Add(time.Minute)); len(ch) != 0 {
		t.Fatalf("tend while on: %+v", ch)
	}
	if got := keys(srv.cloudflareConditions(now)); strings.Contains(got, "blocks") {
		t.Fatalf("blocks alert while ours is on: %s", got)
	}

	// Still under attack when its time is up: renewed.
	c := srv.mit.active("example.org", "")
	ch := srv.mit.tend(ctx, snap, cfg, c.Until.Add(time.Second))
	if len(ch) != 1 || ch[0].action != "renewed the Cloudflare challenge" {
		t.Fatalf("renew: %+v", ch)
	}
	if c2 := srv.mit.active("example.org", ""); !c2.Until.After(c.Until) || !c2.Since.Equal(c.Since.Truncate(time.Second)) {
		t.Fatalf("renewed: %+v was %+v", c2, c)
	}

	// Back to normal, but not for long enough: stays.
	attack.Blocked = 400 // ≤ 2 × usual 300
	t1 := c.Until.Add(time.Hour)
	if ch := srv.mit.tend(ctx, snap, cfg, t1); len(ch) != 0 {
		t.Fatalf("calm, briefly: %+v", ch)
	}
	if ch := srv.mit.tend(ctx, snap, cfg, t1.Add(59*time.Minute)); len(ch) != 0 {
		t.Fatalf("calm 59 m: %+v", ch)
	}
	ch = srv.mit.tend(ctx, snap, cfg, t1.Add(time.Hour))
	if len(ch) != 1 || ch[0].detail != "git.example.org: traffic back to normal for 1h" {
		t.Fatalf("calm 1 h: %+v", ch)
	}
	if f.Rule("z1", cloudflare.RuleRef) != nil || f.Count("z1") != 1 || f.Replaced != 0 {
		t.Fatalf("after: %+v", f.Rules["z1"])
	}
	if got := keys(srv.cloudflareConditions(now)); strings.Contains(got, "challenge") {
		t.Fatalf("still alerting: %s", got)
	}
}

func TestChallengeEnds(t *testing.T) {
	now := time.Now()
	hot := &cloudflare.Traffic{Requests: 100, Blocked: 9000, BlockedDay: 96 * 10}
	snap := cloudflare.Snapshot{Checked: now, Zones: []cloudflare.Zone{{Name: "example.org", Traffic: hot}}}
	srv, f := mitServer(t, snap)
	ctx, cfg := context.Background(), srv.cf.Config()
	if _, err := srv.mit.apply(ctx, "www.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.mit.apply(ctx, "git.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if c := srv.mit.active("example.org", ""); strings.Join(c.Hosts, ",") != "git.example.org,www.example.org" || f.Count("z1") != 2 {
		t.Fatalf("both hosts in one rule: %+v, %d rules", c, f.Count("z1"))
	}
	// Renewed while the attack goes on, but never past most (24 h).
	at := now
	for range 10 {
		c := srv.mit.active("example.org", "")
		at = c.Until.Add(time.Second)
		if ch := srv.mit.tend(ctx, snap, cfg, at); len(ch) == 1 && ch[0].detail == "git.example.org, www.example.org: its time was up" {
			break
		}
	}
	if f.Rule("z1", cloudflare.RuleRef) != nil || at.Sub(now) > 24*time.Hour+time.Minute {
		t.Fatalf("still on at %s", at.Sub(now))
	}

	// One host out leaves the other; the last out takes the rule down.
	if _, err := srv.mit.apply(ctx, "www.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.mit.apply(ctx, "git.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if err := srv.mit.remove(ctx, "www.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if r := f.Rule("z1", cloudflare.RuleRef); r == nil || strings.Contains(r.Expression, "www.") {
		t.Fatalf("one out: %+v", r)
	}
	if err := srv.mit.remove(ctx, "git.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	if f.Rule("z1", cloudflare.RuleRef) != nil || f.Count("z1") != 1 {
		t.Fatalf("last out: %+v", f.Rules["z1"])
	}

	// A host taken out of the settings comes out of the rule.
	if _, err := srv.mit.apply(ctx, "git.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	f.Rules["z1"][1].Description = strings.Replace(f.Rules["z1"][1].Description, "hosts git.example.org", "hosts old.example.org", 1)
	if ch := srv.mit.tend(ctx, snap, cfg, now); len(ch) != 1 || ch[0].detail != "old.example.org: no longer listed in the settings" {
		t.Fatalf("unlisted: %+v", ch)
	}

	// Switched off in the dashboard: left alone, and said.
	if _, err := srv.mit.apply(ctx, "git.example.org", snap, now); err != nil {
		t.Fatal(err)
	}
	f.Rules["z1"][1].Enabled = false
	if ch := srv.mit.tend(ctx, snap, cfg, now.Add(48*time.Hour)); len(ch) != 0 || f.Rule("z1", cloudflare.RuleRef) == nil {
		t.Fatalf("switched off: %+v", ch)
	}
	if c := srv.challengeConditions(now); len(c) != 1 || !strings.HasSuffix(c[0].Title, "is switched off") {
		t.Fatalf("switched off: %+v", c)
	}

	// Cloudflare refusing: after three minutes, an alert.
	f.Token = "rotated"
	srv.mit.tend(ctx, snap, cfg, now)
	if c := srv.challengeConditions(now.Add(2 * time.Minute)); strings.Contains(keys(c), "challenge-error") {
		t.Fatalf("too soon: %s", keys(c))
	}
	if c := srv.challengeConditions(now.Add(3 * time.Minute)); !strings.Contains(keys(c), "warning:cloudflare/challenge-error/example.org") {
		t.Fatalf("error: %s", keys(c))
	}
}

func TestChallengeNeedsAdmin(t *testing.T) {
	srv, _ := mitServer(t, cloudflare.Snapshot{Checked: time.Now(), Zones: []cloudflare.Zone{{Name: "example.org"}}})
	h := srv.Handler()
	req := httptest.NewRequest("POST", "/api/v1/cloudflare/challenge/git.example.org", nil)
	req.Header.Set("X-Beacon", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 && rec.Code != 403 {
		t.Fatalf("without a session: %d", rec.Code)
	}
}

func TestShort(t *testing.T) {
	for d, want := range map[time.Duration]string{6 * time.Hour: "6h", 90 * time.Minute: "1h30m", 30 * time.Minute: "30m", 24 * time.Hour: "24h"} {
		if got := short(d); got != want {
			t.Errorf("short(%s) = %q, want %q", d, got, want)
		}
	}
}
