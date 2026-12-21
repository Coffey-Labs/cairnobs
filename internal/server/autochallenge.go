package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/cairnobs/cairnobs/internal/cloudflare"
	"github.com/cairnobs/cairnobs/internal/weblog"
)

// The challenge going on by itself (cairnobs #94). A launch or a link from a
// big site looks a lot like a crawler, so it waits for three readings to
// agree: Cloudflare sees the zone surge with the host the busiest, the
// site's own access log sees it surge too, and the site is struggling: its
// 5xx share is up, or a host that serves it is out of CPU (a crawler on
// slow pages can keep a server pinned while every answer is a 200). In dry-run it only records when it would have; on, it puts the
// challenge on, and everything else is step one's: renewal, removal, the
// alert, and an admin taking it down at any time. A host an admin took it
// down from stays off until its traffic is normal again.

// signal is one of the three readings for a host.
type signal struct {
	Up   bool   `json:"up"`
	Says string `json:"says"`
}

// autoSignals are a host's three readings now.
type autoSignals struct {
	Edge   signal `json:"edge"`   // Cloudflare: the zone's surge, with the host the busiest
	Origin signal `json:"origin"` // the site's own access log
	Strain signal `json:"strain"` // the site struggling: its 5xx share, or a host serving it out of CPU
}

func (s autoSignals) agree() bool { return s.Edge.Up && s.Origin.Up && s.Strain.Up }
func (s autoSignals) any() bool   { return s.Edge.Up || s.Origin.Up || s.Strain.Up }

// why is the readings in one line, for the audit log.
func (s autoSignals) why() string {
	return fmt.Sprintf("Cloudflare: %s; its log: %s; %s", s.Edge.Says, s.Origin.Says, s.Strain.Says)
}

// autoState is a host's episode, kept in the database so the next lead copy
// picks it up and every copy's Cloudflare page shows it.
type autoState struct {
	AgreeSince *time.Time `json:"agree_since,omitempty"` // the three have agreed since
	Fired      *time.Time `json:"fired,omitempty"`       // this episode put it on, or would have
	Last       *time.Time `json:"last,omitempty"`        // the last time it did or would have
	LastWhy    string     `json:"last_why,omitempty"`
}

// autoStore keeps autoState and the admins' holds in the database's meta
// table, or in memory without one.
type autoStore struct {
	mu  sync.Mutex
	mem map[string]string
}

func autoKey(host string) string     { return "cloudflare/auto/" + host }
func autoHeldKey(host string) string { return "cloudflare/auto-held/" + host }

func (srv *Server) autoMeta(k string) string {
	if srv.db != nil {
		return srv.db.Meta(k)
	}
	srv.autoMem.mu.Lock()
	defer srv.autoMem.mu.Unlock()
	return srv.autoMem.mem[k]
}

func (srv *Server) setAutoMeta(k, v string) {
	if srv.db != nil {
		if err := srv.db.SetMeta(k, v); err != nil {
			log.Printf("cloudflare: can't keep %s: %v", k, err)
		}
		return
	}
	srv.autoMem.mu.Lock()
	defer srv.autoMem.mu.Unlock()
	if srv.autoMem.mem == nil {
		srv.autoMem.mem = map[string]string{}
	}
	srv.autoMem.mem[k] = v
}

func (srv *Server) autoState(host string) autoState {
	var st autoState
	if v := srv.autoMeta(autoKey(host)); v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (srv *Server) putAutoState(host string, st autoState) {
	b, _ := json.Marshal(st)
	srv.setAutoMeta(autoKey(host), string(b))
}

// held is when an admin took host's automatic challenge down; nil: not held.
func (srv *Server) held(host string) *time.Time {
	var unix int64
	if _, err := fmt.Sscan(srv.autoMeta(autoHeldKey(host)), &unix); err != nil || unix == 0 {
		return nil
	}
	t := time.Unix(unix, 0)
	return &t
}

func (srv *Server) setHeld(host string, at time.Time) {
	v := ""
	if !at.IsZero() {
		v = fmt.Sprint(at.Unix())
	}
	srv.setAutoMeta(autoHeldKey(host), v)
}

// siteReading is a web log site summed over the hosts that serve it.
type siteReading struct {
	requests, errors int
	usual            float64 // per 15 minutes the day before; 0: not watched long enough
	hosts            []string
	cpu              float64 // the busiest of those hosts' CPU over about the last minute
	cpuHost          string  // which host that is; "" before any of them reported CPU
}

// recentPoints is how many of a host's latest CPU points make "about the
// last minute": four at the default 15 s interval.
const recentPoints = 4

// recentCPU is the mean of a host's last few CPU points; ok is false
// before it has any.
func recentCPU(points []float64) (pct float64, ok bool) {
	if len(points) == 0 {
		return 0, false
	}
	last := points[max(0, len(points)-recentPoints):]
	for _, v := range last {
		pct += v
	}
	return pct / float64(len(last)), true
}

// siteReadings sums every host's fresh web logs by site name.
func (srv *Server) siteReadings(now time.Time) map[string]*siteReading {
	out := map[string]*siteReading{}
	for _, h := range srv.store.Snapshot() {
		if h.weblogs == nil || now.Sub(h.weblogs.At) >= webLogsFresh {
			continue
		}
		for _, s := range h.weblogs.Sites {
			r := out[s.Name]
			if r == nil {
				r = &siteReading{}
				out[s.Name] = r
			}
			r.requests += s.Requests
			r.errors += s.Errors
			if s.DayMinutes >= weblog.BaselineMinutes {
				r.usual += float64(s.RequestsDay) / (float64(s.DayMinutes) / weblog.Window)
			}
			r.hosts = append(r.hosts, h.name)
			if pct, ok := recentCPU(h.cpu); ok && (r.cpuHost == "" || pct > r.cpu) {
				r.cpu, r.cpuHost = pct, h.name
			}
		}
	}
	return out
}

// readSignals judges host's three readings. A host whose site no agent's
// logs carry never has the origin signal up, and only Cloudflare's 5xx
// share can say it's struggling: which host's CPU to read comes from the logs.
func readSignals(host string, t *cloudflare.Traffic, site *siteReading, siteName string, cf cloudflare.Config, busyCPU float64, th weblog.Thresholds) autoSignals {
	th = th.WithDefaults()
	var s autoSignals
	switch {
	case t == nil || t.Requests == 0:
		s.Edge.Says = "no traffic read"
	default:
		passed, usual := t.Passed()
		busiest := ""
		if len(t.Hosts) > 0 {
			busiest = t.Hosts[0].Host
		}
		switch {
		case usual <= 0:
			s.Edge.Says = "no day before to compare with"
		case passed < cf.SurgeMin || float64(passed) < cf.SurgeFactor*usual:
			s.Edge.Says = fmt.Sprintf("%d let through in 15 minutes, %s usual", passed, times(float64(passed)/usual))
		case busiest != host:
			s.Edge.Says = fmt.Sprintf("a surge (%s usual), but most of it for %s", times(float64(passed)/usual), busiest)
		default:
			s.Edge = signal{true, fmt.Sprintf("%d let through in 15 minutes, %s usual, most for %s", passed, times(float64(passed)/usual), host)}
		}
	}
	switch {
	case site == nil:
		s.Origin.Says = "no agent sends " + siteName + "'s access log"
	case site.usual <= 0:
		s.Origin.Says = fmt.Sprintf("%d requests in 15 minutes, not watched long enough to compare", site.requests)
	case site.requests < th.SurgeMin || float64(site.requests) < th.SurgeFactor*site.usual:
		s.Origin.Says = fmt.Sprintf("%d requests in 15 minutes, %s usual", site.requests, times(float64(site.requests)/site.usual))
	default:
		s.Origin = signal{true, fmt.Sprintf("%d requests in 15 minutes, %s usual", site.requests, times(float64(site.requests)/site.usual))}
	}
	// Struggling: the site's own 5xx share, or Cloudflare's for the zone
	// when the host has most of its 5xx (no agent on the origin, say), or a
	// host that serves it out of CPU while it still answers.
	var logPct, edgePct float64
	if site != nil && site.requests > 0 {
		logPct = 100 * float64(site.errors) / float64(site.requests)
	}
	if t != nil && t.Requests > 0 && len(t.ErrorHosts) > 0 && t.ErrorHosts[0].Host == host {
		edgePct = 100 * float64(t.Errors) / float64(t.Requests)
	}
	busy := site != nil && site.cpuHost != "" && busyCPU < 100 && site.cpu >= busyCPU
	cpu := ""
	if site != nil && site.cpuHost != "" {
		cpu = fmt.Sprintf("; %s's CPU %.0f%%", site.cpuHost, site.cpu)
	}
	switch {
	case site != nil && site.errors >= th.ErrorMin && logPct >= th.ErrorWarnPct:
		s.Strain = signal{true, fmt.Sprintf("%.0f%% answered 5xx (%d)%s", logPct, site.errors, cpu)}
	case t != nil && edgePct > 0 && t.Errors >= cf.ErrorMin && edgePct >= cf.ErrorWarnPct:
		s.Strain = signal{true, fmt.Sprintf("%.0f%% answered 5xx at Cloudflare, most for %s%s", edgePct, host, cpu)}
	case busy:
		s.Strain = signal{true, fmt.Sprintf("%s's CPU %.0f%% (busy from %.0f%%), %.0f%% answered 5xx", site.cpuHost, site.cpu, busyCPU, logPct)}
	case site != nil:
		s.Strain.Says = fmt.Sprintf("%.0f%% answered 5xx%s", logPct, cpu)
	default:
		s.Strain.Says = fmt.Sprintf("%.0f%% answered 5xx at Cloudflare", edgePct)
	}
	return s
}

// autoHost is a listed host whose zone has auto on or in dry run.
type autoHost struct{ host, zone, mode string }

func (srv *Server) autoHosts(snap cloudflare.Snapshot) []autoHost {
	if srv.mit == nil {
		return nil
	}
	mc := srv.mit.ed.Config()
	var out []autoHost
	for h := range mc.Hosts {
		z := mc.ZoneOf(h, zoneNames(snap))
		if m := mc.AutoMode(z); z != "" && m != cloudflare.AutoOff {
			out = append(out, autoHost{h, z, m})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].host < out[j].host })
	return out
}

// hostSignals reads one host's signals from what this copy has now.
func (srv *Server) hostSignals(a autoHost, snap cloudflare.Snapshot, sites map[string]*siteReading) autoSignals {
	mc := srv.mit.ed.Config()
	site := mc.SiteOf(a.host)
	return readSignals(a.host, zoneTraffic(snap, a.zone), sites[site], site, srv.cf.Config(), mc.BusyCPUOf(a.host), srv.cfg.WebLogs)
}

// autoChallenge is the lead copy's minute: for each host with auto set, it
// follows the episode and, when the three have agreed long enough, records
// what it would have done or does it.
func (srv *Server) autoChallenge(ctx context.Context, snap cloudflare.Snapshot, now time.Time) []change {
	hosts := srv.autoHosts(snap)
	if len(hosts) == 0 {
		return nil
	}
	mc := srv.mit.ed.Config()
	sites := srv.siteReadings(now)
	var out []change
	for _, a := range hosts {
		sig := srv.hostSignals(a, snap, sites)
		st := srv.autoState(a.host)
		was := st
		if h := srv.held(a.host); h != nil {
			// An admin took it down: off until traffic is normal again.
			if !sig.any() {
				srv.setHeld(a.host, time.Time{})
				out = append(out, change{"lifted the hold on the automatic Cloudflare challenge", a.host + ": traffic is back to normal"})
			}
			st.AgreeSince, st.Fired = nil, nil
		} else if !sig.agree() {
			if st.Fired != nil && a.mode == cloudflare.AutoDryRun {
				out = append(out, change{"dry run: Cloudflare challenge would no longer be called for", fmt.Sprintf("%s: the readings stopped agreeing after %s", a.host, short(now.Sub(*st.AgreeSince).Round(time.Minute)))})
			}
			st.AgreeSince, st.Fired = nil, nil
		} else {
			if st.AgreeSince == nil {
				t := now
				st.AgreeSince = &t
			}
			if st.Fired == nil && now.Sub(*st.AgreeSince) >= mc.AgreeFor {
				if act, ok := srv.fire(ctx, a, sig, snap, now); ok {
					t := now
					st.Fired, st.Last, st.LastWhy = &t, &t, sig.why()
					if act.action != "" {
						out = append(out, act)
					}
				}
			}
		}
		if !sameAutoState(st, was) {
			srv.putAutoState(a.host, st)
		}
		if sig.any() {
			log.Printf("cloudflare: auto %s (%s): %s", a.host, a.mode, sig.why())
		}
	}
	return out
}

// fire records what auto would do, or does it. ok is false when putting it
// on failed, so the next minute tries again.
func (srv *Server) fire(ctx context.Context, a autoHost, sig autoSignals, snap cloudflare.Snapshot, now time.Time) (change, bool) {
	if a.mode == cloudflare.AutoDryRun {
		return change{"dry run: would have put a Cloudflare challenge on", a.host + ": " + sig.why()}, true
	}
	if r := srv.mit.active(a.zone, a.host); r != nil && r.Enabled {
		return change{}, true // already on: renewal is tend's
	}
	c, err := srv.mit.apply(ctx, a.host, snap, now)
	if err != nil {
		log.Printf("cloudflare: auto %s: can't put the challenge on: %v", a.host, err)
		return change{}, false
	}
	return change{"put a Cloudflare challenge on", fmt.Sprintf("%s until %s UTC, by itself: %s", a.host, c.Until.UTC().Format("15:04"), sig.why())}, true
}

func sameAutoState(a, b autoState) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// autoView is a host's auto reading on the Cloudflare page.
type autoView struct {
	Mode string `json:"mode"`
	autoSignals
	autoState
	Held *time.Time `json:"held,omitempty"`
}

func (srv *Server) autoViews(snap cloudflare.Snapshot, now time.Time) map[string]autoView {
	hosts := srv.autoHosts(snap)
	if len(hosts) == 0 {
		return nil
	}
	sites := srv.siteReadings(now)
	out := map[string]autoView{}
	for _, a := range hosts {
		out[a.host] = autoView{Mode: a.mode, autoSignals: srv.hostSignals(a, snap, sites), autoState: srv.autoState(a.host), Held: srv.held(a.host)}
	}
	return out
}

// autoFired is why auto put host's challenge on, when it did in this
// episode; "" otherwise.
func (srv *Server) autoFired(zone, host string) string {
	if srv.mit.ed.Config().AutoMode(zone) != cloudflare.AutoOn {
		return ""
	}
	if st := srv.autoState(host); st.Fired != nil {
		return st.LastWhy
	}
	return ""
}

// autoTakenDown holds host off auto after an admin took its challenge
// down, and says so for the audit log; "" when auto isn't on for it.
func (srv *Server) autoTakenDown(zone, host string, now time.Time) string {
	if srv.mit.ed.Config().AutoMode(zone) != cloudflare.AutoOn {
		return ""
	}
	srv.setHeld(host, now)
	st := srv.autoState(host)
	st.AgreeSince, st.Fired = nil, nil
	srv.putAutoState(host, st)
	return "; it won't go on by itself again until traffic is normal"
}

// autoPutOn clears a hold when an admin puts the challenge on themselves.
func (srv *Server) autoPutOn(host string) {
	if srv.held(host) != nil {
		srv.setHeld(host, time.Time{})
	}
}
