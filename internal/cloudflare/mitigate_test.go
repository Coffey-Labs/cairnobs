package cloudflare

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const wafToken = "test-waf-token-not-real"

func editor(t *testing.T, f *FakeRules, m Mitigation) *Editor {
	t.Helper()
	dir := t.TempDir()
	ro, rw := filepath.Join(dir, "ro"), filepath.Join(dir, "rw")
	os.WriteFile(ro, []byte(token+"\n"), 0o600)
	os.WriteFile(rw, []byte(wafToken+"\n"), 0o600)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	m.TokenFile = rw
	w, err := New(Config{TokenFile: ro, API: srv.URL, Mitigation: &m})
	if err != nil {
		t.Fatal(err)
	}
	return w.Editor()
}

func TestMitigationSettings(t *testing.T) {
	m := Mitigation{TokenFile: "x", Hosts: map[string]MitigationHost{
		"git.example.org": {Never: []string{"/api/", ".git/", "/raw/"}},
		"www.example.org": {Paths: []string{"/search"}},
	}}
	m.Defaults()
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	if m.Lasts != 6*time.Hour || m.Calm != time.Hour || m.Most != 24*time.Hour || m.BusyCPU != 85 {
		t.Fatalf("defaults: %+v", m)
	}
	want := `(http.host eq "git.example.org" and not (http.request.uri.path contains "/api/" or http.request.uri.path contains ".git/" or http.request.uri.path contains "/raw/" or http.request.uri.path contains "/.well-known/"))` +
		` or (http.host eq "www.example.org" and (http.request.uri.path contains "/search") and not (http.request.uri.path contains "/api/" or http.request.uri.path contains "/.well-known/"))`
	if got := m.Expression([]string{"git.example.org", "www.example.org"}); got != want {
		t.Fatalf("expression:\n got %s\nwant %s", got, want)
	}
	// A host's own busy_cpu wins; the others have the one for every host.
	m.Hosts["www.example.org"] = MitigationHost{Paths: []string{"/search"}, BusyCPU: 45}
	if err := m.Check(); err != nil || m.BusyCPUOf("www.example.org") != 45 || m.BusyCPUOf("git.example.org") != 85 || m.BusyCPUOf("unlisted.example.org") != 85 {
		t.Fatalf("busy_cpu per host: %v", err)
	}
	if z := m.ZoneOf("git.example.org", []string{"org", "example.org", "other.org"}); z != "example.org" {
		t.Fatalf("zone: %q", z)
	}
	for name, bad := range map[string]Mitigation{
		"no token":        {Hosts: m.Hosts},
		"no hosts":        {TokenFile: "x"},
		"quote in a path": {TokenFile: "x", Hosts: map[string]MitigationHost{"a.example.org": {Never: []string{`/a"b`}}}},
		"not a host":      {TokenFile: "x", Hosts: map[string]MitigationHost{"a b": {}}},
		"wrong zone":      {TokenFile: "x", Hosts: map[string]MitigationHost{"a.example.org": {Zone: "other.org"}}},
		"most < lasts":    {TokenFile: "x", Lasts: 30 * time.Hour, Hosts: map[string]MitigationHost{"a.example.org": {}}},
		"busy_cpu > 100":  {TokenFile: "x", BusyCPU: 150, Hosts: map[string]MitigationHost{"a.example.org": {}}},
		"busy_cpu < 0":    {TokenFile: "x", BusyCPU: -1, Hosts: map[string]MitigationHost{"a.example.org": {}}},
		"host's > 100":    {TokenFile: "x", Hosts: map[string]MitigationHost{"a.example.org": {BusyCPU: 101}}},
		"host's < 0":      {TokenFile: "x", Hosts: map[string]MitigationHost{"a.example.org": {BusyCPU: -5}}},
	} {
		bad.Defaults()
		if bad.Check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMitigationRule(t *testing.T) {
	ctx := context.Background()
	operator := FakeRule{ID: "theirs", Action: "block", Expression: `ip.src eq 192.0.2.1`, Description: "operator's own", Enabled: true}
	f := &FakeRules{Token: wafToken, Zones: map[string]string{"example.org": "z1", "fresh.org": "z2"},
		Rules: map[string][]FakeRule{"z1": {operator}}}
	ed := editor(t, f, Mitigation{Hosts: map[string]MitigationHost{"git.example.org": {}, "www.example.org": {}, "git.fresh.org": {}}})

	id, err := ed.ZoneID(ctx, "example.org")
	if err != nil || id != "z1" {
		t.Fatalf("zone ID: %q %v", id, err)
	}
	if _, err := ed.ZoneID(ctx, "unknown.org"); err == nil {
		t.Fatal("an unknown zone has an ID")
	}
	c, err := ed.Read(ctx, "example.org", "z1")
	if err != nil || c == nil || c.RuleID != "" || c.RulesetID != "rs-z1" {
		t.Fatalf("read before: %+v %v", c, err)
	}
	now := time.Date(2026, 12, 13, 21, 0, 0, 0, time.UTC)
	c.Hosts, c.Since, c.Until, c.Usual = []string{"git.example.org"}, now, now.Add(6*time.Hour), 581
	if err := ed.Put(ctx, c); err != nil {
		t.Fatal(err)
	}
	r := f.Rule("z1", RuleRef)
	if r == nil || r.Action != "managed_challenge" || !strings.Contains(r.Expression, `"git.example.org"`) || !r.Enabled {
		t.Fatalf("added: %+v", r)
	}
	if r.Description != "Cairn OBS challenge until 2026-12-14T03:00:00Z; since 2026-12-13T21:00:00Z; usual 581; hosts git.example.org" {
		t.Fatalf("description: %s", r.Description)
	}
	back, err := ed.Read(ctx, "example.org", "z1")
	if err != nil || back.RuleID != r.ID || !back.Until.Equal(c.Until) || !back.Since.Equal(now) || back.Usual != 581 || strings.Join(back.Hosts, ",") != "git.example.org" {
		t.Fatalf("read back: %+v %v", back, err)
	}
	back.Hosts = []string{"git.example.org", "www.example.org"}
	if err := ed.Put(ctx, back); err != nil {
		t.Fatal(err)
	}
	if r := f.Rule("z1", RuleRef); !strings.Contains(r.Expression, `"www.example.org"`) || f.Count("z1") != 2 {
		t.Fatalf("changed: %+v, %d rules", r, f.Count("z1"))
	}
	if err := ed.Delete(ctx, back); err != nil {
		t.Fatal(err)
	}
	if f.Rule("z1", RuleRef) != nil || f.Count("z1") != 1 || f.Rules["z1"][0] != operator {
		t.Fatalf("after delete: %+v", f.Rules["z1"])
	}

	// A zone with no custom rules at all gets its entry point made.
	c2, err := ed.Read(ctx, "fresh.org", "z2")
	if err != nil || c2.RulesetID != "" {
		t.Fatalf("fresh zone: %+v %v", c2, err)
	}
	c2.Hosts, c2.Since, c2.Until = []string{"git.fresh.org"}, now, now.Add(time.Hour)
	if err := ed.Put(ctx, c2); err != nil || c2.RuleID == "" || f.Count("z2") != 1 {
		t.Fatalf("fresh put: %+v %v", c2, err)
	}
	if f.Replaced != 0 {
		t.Fatalf("replaced an existing entry point %d times", f.Replaced)
	}

	// A description someone edited: the hosts come from the expression.
	f.Rules["z1"] = append(f.Rules["z1"], FakeRule{ID: "x", Ref: RuleRef, Action: "managed_challenge", Expression: ed.Config().Expression([]string{"www.example.org"}), Description: "edited", Enabled: true})
	if c, err := ed.Read(ctx, "example.org", "z1"); err != nil || strings.Join(c.Hosts, ",") != "www.example.org" {
		t.Fatalf("edited description: %+v %v", c, err)
	}

	// A full zone says why.
	for i := range 3 {
		f.Rules["z1"] = append(f.Rules["z1"], FakeRule{ID: "f" + string(rune('a'+i)), Action: "block", Expression: "true"})
	}
	full := &Challenge{Zone: "example.org", ZoneID: "z1", RulesetID: "rs-z1", Hosts: []string{"git.example.org"}, Since: now, Until: now}
	if err := ed.Put(ctx, full); err == nil || !strings.Contains(err.Error(), "5 out of 5") {
		t.Fatalf("full zone: %v", err)
	}
	for _, call := range f.Calls {
		if !strings.HasPrefix(call, "GET ") && strings.Contains(call, "/rules/theirs") {
			t.Fatalf("touched the operator's rule: %s", call)
		}
	}
}
