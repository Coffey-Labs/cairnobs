package server

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cairnobs/cairnobs/internal/cloudflare"
)

// mitigator keeps obs-beacond's Managed Challenge rule, one per zone
// (cairnobs #90): an admin puts it on a listed host from the Cloudflare
// page, and the lead copy renews it while the attack goes on and takes it
// down once traffic is back to normal or its time is up. The rule's own
// description carries its hosts and times, so what's here is only what was
// last read from Cloudflare.
type mitigator struct {
	ed *cloudflare.Editor

	mu        sync.Mutex                       // held across the Cloudflare calls, so two changes never cross
	ids       map[string]string                // zone → zone ID
	rules     map[string]*cloudflare.Challenge // zone → its rule as last read; nil: none
	calmSince map[string]time.Time
	errs      map[string]string
	errSince  map[string]time.Time
}

func newMitigator(ed *cloudflare.Editor) *mitigator {
	return &mitigator{ed: ed, ids: map[string]string{}, rules: map[string]*cloudflare.Challenge{},
		calmSince: map[string]time.Time{}, errs: map[string]string{}, errSince: map[string]time.Time{}}
}

// zones lists the zones of the hosts that may be challenged, by name.
func (m *mitigator) zones(known []string) map[string][]string {
	out := map[string][]string{}
	cfg := m.ed.Config()
	for h := range cfg.Hosts {
		if z := cfg.ZoneOf(h, known); z != "" {
			out[z] = append(out[z], h)
		}
	}
	for z := range out {
		sort.Strings(out[z])
	}
	return out
}

func zoneNames(s cloudflare.Snapshot) []string {
	var out []string
	for _, z := range s.Zones {
		out = append(out, z.Name)
	}
	return out
}

func zoneTraffic(s cloudflare.Snapshot, zone string) *cloudflare.Traffic {
	for _, z := range s.Zones {
		if z.Name == zone {
			return z.Traffic
		}
	}
	return nil
}

// read reads a zone's rule fresh. Callers hold m.mu.
func (m *mitigator) read(ctx context.Context, zone string, now time.Time) (*cloudflare.Challenge, error) {
	id := m.ids[zone]
	if id == "" {
		var err error
		if id, err = m.ed.ZoneID(ctx, zone); err != nil {
			return nil, m.failed(zone, err, now)
		}
		m.ids[zone] = id
	}
	c, err := m.ed.Read(ctx, zone, id)
	if err != nil {
		return nil, m.failed(zone, err, now)
	}
	if c == nil {
		c = &cloudflare.Challenge{Zone: zone, ZoneID: id}
	}
	return c, nil
}

func (m *mitigator) failed(zone string, err error, now time.Time) error {
	if m.errs[zone] == "" {
		m.errSince[zone] = now
	}
	m.errs[zone] = err.Error()
	return err
}

// keep records what a change left, and clears the zone's error.
func (m *mitigator) keep(zone string, c *cloudflare.Challenge) {
	if c == nil || c.RuleID == "" {
		m.rules[zone] = nil
		delete(m.calmSince, zone)
	} else {
		cp := *c
		m.rules[zone] = &cp
	}
	delete(m.errs, zone)
	delete(m.errSince, zone)
}

// usual is the zone's blocked requests per 15 minutes the day before.
func usual(t *cloudflare.Traffic) int {
	if t == nil {
		return 0
	}
	return int(math.Round(float64(t.BlockedDay) / 96))
}

// apply puts the challenge on host, or keeps it on for another full spell
// when it's already there.
func (m *mitigator) apply(ctx context.Context, host string, snap cloudflare.Snapshot, now time.Time) (*cloudflare.Challenge, error) {
	cfg := m.ed.Config()
	zone := cfg.ZoneOf(host, zoneNames(snap))
	if zone == "" {
		return nil, fmt.Errorf("%s isn't in a zone obs-beacond reads", host)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.read(ctx, zone, now)
	if err != nil {
		return nil, err
	}
	if c.RuleID == "" {
		c.Hosts, c.Since, c.Usual = nil, now, usual(zoneTraffic(snap, zone))
	}
	if !slices.Contains(c.Hosts, host) {
		c.Hosts = append(c.Hosts, host)
		sort.Strings(c.Hosts)
	}
	c.Until = now.Add(cfg.Lasts)
	if c.Until.Sub(c.Since) > cfg.Most {
		c.Since = now // an admin asked again: renewals count from now
	}
	if err := m.ed.Put(ctx, c); err != nil {
		return nil, m.failed(zone, err, now)
	}
	m.keep(zone, c)
	delete(m.calmSince, zone)
	return c, nil
}

// remove takes host out of the challenge, and the rule down when it was the last.
func (m *mitigator) remove(ctx context.Context, host string, snap cloudflare.Snapshot, now time.Time) error {
	mc := m.ed.Config()
	zone := mc.ZoneOf(host, zoneNames(snap))
	if zone == "" {
		return fmt.Errorf("%s isn't in a zone obs-beacond reads", host)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, err := m.read(ctx, zone, now)
	if err != nil {
		return err
	}
	if c.RuleID == "" || !slices.Contains(c.Hosts, host) {
		m.keep(zone, c)
		return nil
	}
	c.Hosts = slices.DeleteFunc(c.Hosts, func(h string) bool { return h == host })
	if len(c.Hosts) == 0 {
		err = m.ed.Delete(ctx, c)
	} else {
		err = m.ed.Put(ctx, c)
	}
	if err != nil {
		return m.failed(zone, err, now)
	}
	m.keep(zone, c)
	return nil
}

// change is one thing tend did, for the audit log.
type change struct{ action, detail string }

// calm says whether a zone's challenges are back to what it saw before the
// rule: its blocked requests no more than twice the usual, or block_min.
func calm(t *cloudflare.Traffic, c *cloudflare.Challenge, cfg cloudflare.Config) bool {
	return t != nil && t.Blocked <= max(cfg.BlockMin, 2*c.Usual)
}

// tend reads each zone's rule and renews it, takes it down or brings it in
// line with the settings. The lead copy runs it every minute.
func (m *mitigator) tend(ctx context.Context, snap cloudflare.Snapshot, cfg cloudflare.Config, now time.Time) []change {
	mc := m.ed.Config()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []change
	for zone := range m.zones(zoneNames(snap)) {
		c, err := m.read(ctx, zone, now)
		if err != nil {
			continue
		}
		if c.RuleID == "" {
			m.keep(zone, c)
			continue
		}
		if !c.Enabled {
			m.keep(zone, c) // switched off in Cloudflare's dashboard: left as it is
			continue
		}
		// Hosts taken out of the settings come out of the rule.
		hosts := slices.DeleteFunc(slices.Clone(c.Hosts), func(h string) bool { _, ok := mc.Hosts[h]; return !ok })
		if calm(zoneTraffic(snap, zone), c, cfg) {
			if _, ok := m.calmSince[zone]; !ok {
				m.calmSince[zone] = now
			}
		} else {
			delete(m.calmSince, zone)
		}
		since, isCalm := m.calmSince[zone]
		what := strings.Join(c.Hosts, ", ")
		var act change
		switch {
		case len(hosts) == 0:
			err, act = m.ed.Delete(ctx, c), change{"took down the Cloudflare challenge", what + ": no longer listed in the settings"}
		case isCalm && now.Sub(since) >= mc.Calm:
			err, act = m.ed.Delete(ctx, c), change{"took down the Cloudflare challenge", fmt.Sprintf("%s: traffic back to normal for %s", what, short(mc.Calm))}
		case !now.Before(c.Until) && !isCalm && now.Sub(c.Since) < mc.Most:
			c.Hosts, c.Until = hosts, now.Add(mc.Lasts)
			if most := c.Since.Add(mc.Most); c.Until.After(most) {
				c.Until = most
			}
			err, act = m.ed.Put(ctx, c), change{"renewed the Cloudflare challenge", fmt.Sprintf("%s until %s UTC: still under attack", what, c.Until.UTC().Format("15:04"))}
		case !now.Before(c.Until):
			err, act = m.ed.Delete(ctx, c), change{"took down the Cloudflare challenge", what + ": its time was up"}
		case len(hosts) != len(c.Hosts) || c.Expr != mc.Expression(hosts):
			c.Hosts = hosts
			err, act = m.ed.Put(ctx, c), change{"updated the Cloudflare challenge", strings.Join(hosts, ", ") + ": to match the settings"}
		default:
			m.keep(zone, c)
			continue
		}
		if err != nil {
			_ = m.failed(zone, err, now)
			continue
		}
		m.keep(zone, c)
		out = append(out, act)
	}
	return out
}

// active is the zone's rule when one is on; host "" for any host.
func (m *mitigator) active(zone, host string) *cloudflare.Challenge {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.rules[zone]
	if c == nil || host != "" && !slices.Contains(c.Hosts, host) {
		return nil
	}
	cp := *c
	return &cp
}

// tendChallenges runs tend every minute on the lead copy.
func (srv *Server) tendChallenges(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if srv.cf.Snapshot().Checked.IsZero() {
			// Nothing read yet: the zones aren't known.
		} else {
			for _, c := range srv.mit.tend(ctx, srv.cf.Snapshot(), srv.cf.Config(), time.Now()) {
				srv.audit("Cairn OBS", c.action, c.detail)
				log.Printf("cloudflare: %s: %s", c.action, c.detail)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// challengeConditions are the zones' rules as alerts: on (a warning, so the
// channels that follow incidents hear it go on and come off), and the rule
// failing to change.
func (srv *Server) challengeConditions(now time.Time) []Condition {
	if srv.mit == nil {
		return nil
	}
	mc := srv.mit.ed.Config()
	snap := srv.cf.Snapshot()
	srv.mit.mu.Lock()
	defer srv.mit.mu.Unlock()
	var out []Condition
	const href = "/cloudflare#challenge"
	for zone, c := range srv.mit.rules {
		if c == nil {
			continue
		}
		what := strings.Join(c.Hosts, ", ")
		if !c.Enabled {
			out = append(out, Condition{Key: "cloudflare/challenge/" + zone, Severity: "warning",
				Title:  "Cairn OBS's Cloudflare challenge on " + what + " is switched off",
				Detail: "Someone switched the rule off in Cloudflare's dashboard; obs-beacond leaves it alone. Delete it there, or take it down on the Cloudflare page.", Href: href})
			continue
		}
		detail := fmt.Sprintf("A Managed Challenge on %s until %s UTC, renewed while the attack goes on (up to %s in all), and taken down after %s back to normal.",
			what, c.Until.UTC().Format("15:04"), short(mc.Most), short(mc.Calm))
		for _, h := range c.Hosts {
			if why := srv.autoFired(zone, h); why != "" {
				detail += fmt.Sprintf(" It went on %s by itself (%s).", h, why)
			}
		}
		if t := zoneTraffic(snap, zone); t != nil {
			detail += fmt.Sprintf(" %d requests blocked or challenged in the last 15 minutes (about %d before it), %d got past a challenge.", t.Blocked, c.Usual, t.Solved)
		}
		out = append(out, Condition{Key: "cloudflare/challenge/" + zone, Severity: "warning",
			Title: "Cairn OBS is challenging visitors to " + what, Detail: detail + " Take it down on the Cloudflare page.", Href: href})
	}
	for zone, e := range srv.mit.errs {
		if now.Sub(srv.mit.errSince[zone]) >= 3*time.Minute {
			out = append(out, Condition{Key: "cloudflare/challenge-error/" + zone, Severity: "warning",
				Title:  "Can't manage Cairn OBS's Cloudflare challenge on " + zone,
				Detail: e + ". A challenge that's on stays on until this clears or someone takes it down in Cloudflare.", Href: href})
		}
	}
	return out
}

// short is a duration as people say it: 6h, 90m, 1h30m.
func short(d time.Duration) string {
	s := d.String() // 6h0m0s, 1h30m0s, 30m0s
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// challengeOffer is the sentence an alert about host adds when a challenge
// could go on it; "" when host isn't listed or already has one.
func (srv *Server) challengeOffer(zone, host string) string {
	if srv.mit == nil || host == "" {
		return ""
	}
	if _, ok := srv.mit.ed.Config().Hosts[host]; !ok || srv.mit.active(zone, host) != nil {
		return ""
	}
	return " Cairn OBS can put a Managed Challenge on " + host + " from the Cloudflare page."
}

// offered lists the hosts an alert names as busiest or failing, by zone.
func offered(s cloudflare.Snapshot, cfg cloudflare.Config) map[string]bool {
	out := map[string]bool{}
	for _, z := range s.Zones {
		t := z.Traffic
		if t == nil || t.Requests == 0 {
			continue
		}
		if passed, usual := t.Passed(); usual > 0 && passed >= cfg.SurgeMin && float64(passed) >= cfg.SurgeFactor*usual && len(t.Hosts) > 0 {
			out[t.Hosts[0].Host] = true
		}
		if pct := 100 * float64(t.Errors) / float64(t.Requests); t.Errors >= cfg.ErrorMin && pct >= cfg.ErrorWarnPct && len(t.ErrorHosts) > 0 {
			out[t.ErrorHosts[0].Host] = true
		}
	}
	return out
}

// challengeView is the Cloudflare page's list of hosts that may be challenged.
type challengeView struct {
	Host    string     `json:"host"`
	Zone    string     `json:"zone"`
	Paths   []string   `json:"paths"`
	Never   []string   `json:"never"`
	On      bool       `json:"on"`
	Until   *time.Time `json:"until,omitempty"`
	Offered bool       `json:"offered"`        // an alert names it
	Auto    *autoView  `json:"auto,omitempty"` // its zone has auto on or in dry run
	BusyCPU float64    `json:"busy_cpu"`       // its server is struggling from this CPU %
}

func (srv *Server) challengeViews() map[string]any {
	if srv.mit == nil {
		return map[string]any{"configured": false}
	}
	mc := srv.mit.ed.Config()
	snap := srv.cf.Snapshot()
	known := zoneNames(snap)
	off := offered(snap, srv.cf.Config())
	auto := srv.autoViews(snap, time.Now())
	hosts := []challengeView{}
	for h, c := range mc.Hosts {
		v := challengeView{Host: h, Zone: mc.ZoneOf(h, known), Paths: nonNilStrings(c.Paths), Never: c.Never, BusyCPU: mc.BusyCPUOf(h)}
		if r := srv.mit.active(v.Zone, h); r != nil && r.Enabled {
			v.On, v.Until = true, &r.Until
		}
		v.Offered = !v.On && off[h]
		if a, ok := auto[h]; ok {
			v.Auto = &a
		}
		hosts = append(hosts, v)
	}
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].Host < hosts[j].Host })
	return map[string]any{"configured": true, "hosts": hosts,
		"lasts_s": int(mc.Lasts / time.Second), "calm_s": int(mc.Calm / time.Second), "most_s": int(mc.Most / time.Second),
		"agree_for_s": int(mc.AgreeFor / time.Second), "busy_cpu": mc.BusyCPU}
}

func (srv *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	if srv.mit == nil {
		http.NotFound(w, r)
		return
	}
	host := r.PathValue("host")
	if _, ok := srv.mit.ed.Config().Hosts[host]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": host + " isn't listed under cloudflare.mitigation.hosts"})
		return
	}
	who := "someone"
	if _, s, ok := srv.sessions.get(r); ok {
		who = s.User
	}
	snap, now := srv.cf.Snapshot(), time.Now()
	if r.Method == http.MethodDelete {
		if err := srv.mit.remove(r.Context(), host, snap, now); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		srv.audit(who, "took down the Cloudflare challenge", host+srv.autoTakenDown(srv.mit.ed.Config().ZoneOf(host, zoneNames(snap)), host, now))
		writeJSON(w, http.StatusOK, map[string]any{"host": host, "on": false})
		return
	}
	c, err := srv.mit.apply(r.Context(), host, snap, now)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	srv.autoPutOn(host)
	srv.audit(who, "put a Cloudflare challenge on", fmt.Sprintf("%s until %s UTC", host, c.Until.UTC().Format("15:04")))
	writeJSON(w, http.StatusOK, map[string]any{"host": host, "on": true, "until": c.Until})
}
