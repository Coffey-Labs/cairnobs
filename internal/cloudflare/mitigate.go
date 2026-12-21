package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Mitigation is the cloudflare.mitigation section: a Managed Challenge rule
// obs-beacond adds to a zone's custom rules when an admin asks, and takes
// down again by itself (cairnobs #90). It never blocks, and it never
// touches a rule it didn't make: it adds, changes and deletes its own one
// rule per zone, found by its ref.
type Mitigation struct {
	// TokenFile holds a second API token, kept apart from the read-only one:
	// Zone → Zone WAF → Edit and Zone → Zone → Read, on the zones of Hosts.
	TokenFile string        `yaml:"token_file"`
	Lasts     time.Duration `yaml:"lasts"` // how long a challenge stays on; default 6h
	Calm      time.Duration `yaml:"calm"`  // comes down early after this long back to normal; default 1h
	Most      time.Duration `yaml:"most"`  // renewed while the attack goes on, up to this long in all; default 24h
	// Hosts that may be challenged. A host not listed never is.
	Hosts map[string]MitigationHost `yaml:"hosts"`
	// Auto lets the challenge go on by itself, per zone (cairnobs #94):
	// "dry-run" only records when it would have, "on" does it; "off", or a
	// zone left out, never does. It goes on when the zone's surge, the
	// site's surge in its own access log and the site struggling (its 5xx
	// share, or a host that serves it out of CPU) all agree for AgreeFor.
	Auto map[string]string `yaml:"auto"`
	// AgreeFor is how long the three must agree; default 5m.
	AgreeFor time.Duration `yaml:"agree_for"`
	// BusyCPU is the CPU percent, over about the last minute, at which a
	// host serving the site counts as struggling even while it answers
	// without errors; default 85. 100 leaves only the 5xx share. A host's
	// own busy_cpu wins over this one.
	BusyCPU float64 `yaml:"busy_cpu"`
}

// Auto modes.
const (
	AutoOff    = "off"
	AutoDryRun = "dry-run"
	AutoOn     = "on"
)

// AutoMode is a zone's auto setting: AutoOff when it isn't set.
func (m Mitigation) AutoMode(zone string) string {
	if v := m.Auto[zone]; v != "" {
		return v
	}
	return AutoOff
}

// SiteOf is the web log site a listed host's own traffic is in: its site
// setting, else its name with the dots as dashes, the way
// git-example-org_access.log names git.example.org.
func (m Mitigation) SiteOf(host string) string {
	if s := m.Hosts[host].Site; s != "" {
		return s
	}
	return strings.ReplaceAll(host, ".", "-")
}

// MitigationHost says which of a host's paths a challenge may cover.
type MitigationHost struct {
	Zone string `yaml:"zone"` // default: the zone the host's name ends in
	// Paths limits the challenge to paths containing one of these, such as
	// "/blame/"; empty: every path but Never's.
	Paths []string `yaml:"paths"`
	// Never are paths that are never challenged: anything a program rather
	// than a browser fetches breaks outright behind a challenge (git over
	// HTTPS, APIs, raw files, webhooks). "/.well-known/" is always added, for
	// ACME and the like. Default ["/api/"].
	Never []string `yaml:"never"`
	// Site is the host's site in the web logs agents send (the access log's
	// name, as the host page shows it), for auto; default the host's name
	// with the dots as dashes.
	Site string `yaml:"site"`
	// BusyCPU is this host's own busy_cpu, for a site that can't use its whole
	// server (a container capped at half the CPUs never takes it to 85%);
	// 0: the one for every host.
	BusyCPU float64 `yaml:"busy_cpu"`
}

// BusyCPUOf is the CPU percent at which a listed host's server counts as
// struggling: its own busy_cpu, else the one for every host.
func (m Mitigation) BusyCPUOf(host string) float64 {
	if b := m.Hosts[host].BusyCPU; b > 0 {
		return b
	}
	return m.BusyCPU
}

// RuleRef is the ref of the one rule obs-beacond keeps in a zone.
const RuleRef = "cairnobs_mitigation"

// Defaults fills in what was left out.
func (m *Mitigation) Defaults() {
	if m.Lasts == 0 {
		m.Lasts = 6 * time.Hour
	}
	if m.Calm == 0 {
		m.Calm = time.Hour
	}
	if m.Most == 0 {
		m.Most = 24 * time.Hour
	}
	if m.AgreeFor == 0 {
		m.AgreeFor = 5 * time.Minute
	}
	if m.BusyCPU == 0 {
		m.BusyCPU = 85
	}
	for h, c := range m.Hosts {
		if c.Never == nil {
			c.Never = []string{"/api/"}
		}
		if !slices.Contains(c.Never, "/.well-known/") {
			c.Never = append(c.Never, "/.well-known/")
		}
		m.Hosts[h] = c
	}
}

// Check refuses what would make a broken or surprising rule.
func (m Mitigation) Check() error {
	if m.TokenFile == "" {
		return errors.New("cloudflare.mitigation: token_file is required (a token that can edit WAF rules, not the read-only one)")
	}
	if len(m.Hosts) == 0 {
		return errors.New("cloudflare.mitigation: list the hosts that may be challenged")
	}
	if m.Most < m.Lasts {
		return fmt.Errorf("cloudflare.mitigation: most (%s) is shorter than lasts (%s)", m.Most, m.Lasts)
	}
	for z, v := range m.Auto {
		if v != AutoOff && v != AutoDryRun && v != AutoOn {
			return fmt.Errorf("cloudflare.mitigation.auto: %s: %q isn't off, dry-run or on", z, v)
		}
		in := false
		for h, c := range m.Hosts {
			in = in || c.Zone == z || c.Zone == "" && (h == z || strings.HasSuffix(h, "."+z))
		}
		if !in && v != AutoOff {
			return fmt.Errorf("cloudflare.mitigation.auto: no listed host is in zone %s", z)
		}
	}
	if m.AgreeFor < 0 {
		return errors.New("cloudflare.mitigation: agree_for can't be negative")
	}
	if m.BusyCPU < 0 || m.BusyCPU > 100 {
		return fmt.Errorf("cloudflare.mitigation: busy_cpu (%g) is a percent, up to 100", m.BusyCPU)
	}
	for h, c := range m.Hosts {
		if !hostName.MatchString(h) {
			return fmt.Errorf("cloudflare.mitigation: %q isn't a host name", h)
		}
		if c.BusyCPU < 0 || c.BusyCPU > 100 {
			return fmt.Errorf("cloudflare.mitigation: %s: busy_cpu (%g) is a percent, up to 100", h, c.BusyCPU)
		}
		if c.Zone != "" && !strings.HasSuffix(h, "."+c.Zone) && h != c.Zone {
			return fmt.Errorf("cloudflare.mitigation: %s isn't in zone %s", h, c.Zone)
		}
		for _, p := range append(slices.Clone(c.Paths), c.Never...) {
			if p == "" || strings.ContainsAny(p, "\"\\\n") {
				return fmt.Errorf("cloudflare.mitigation: %s: path %q can't go in a rule", h, p)
			}
		}
	}
	return nil
}

var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// ZoneOf is the zone a listed host is in: its zone setting, else the
// longest of zones its name ends in; "" when none.
func (m Mitigation) ZoneOf(host string, zones []string) string {
	if z := m.Hosts[host].Zone; z != "" {
		return z
	}
	best := ""
	for _, z := range zones {
		if (host == z || strings.HasSuffix(host, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// Expression is the rule's filter for hosts, in Cloudflare's rules language.
func (m Mitigation) Expression(hosts []string) string {
	var parts []string
	for _, h := range hosts {
		c := m.Hosts[h]
		e := fmt.Sprintf(`http.host eq "%s"`, h)
		if len(c.Paths) > 0 {
			e += " and (" + contains(c.Paths) + ")"
		}
		if len(c.Never) > 0 {
			e += " and not (" + contains(c.Never) + ")"
		}
		parts = append(parts, "("+e+")")
	}
	return strings.Join(parts, " or ")
}

func contains(paths []string) string {
	var or []string
	for _, p := range paths {
		or = append(or, fmt.Sprintf(`http.request.uri.path contains "%s"`, p))
	}
	return strings.Join(or, " or ")
}

// Challenge is obs-beacond's rule in one zone, as its description keeps it:
// the rule carries its own state, so a restart or another copy taking over
// picks it up from Cloudflare.
type Challenge struct {
	Zone      string    `json:"zone"`
	ZoneID    string    `json:"-"`
	RulesetID string    `json:"-"`
	RuleID    string    `json:"-"`
	Hosts     []string  `json:"hosts"`
	Since     time.Time `json:"since"`   // first put on
	Until     time.Time `json:"until"`   // comes down then unless renewed
	Usual     int       `json:"usual"`   // the zone's blocked requests per 15 minutes before it
	Enabled   bool      `json:"enabled"` // someone may switch it off in the dashboard
	Expr      string    `json:"-"`
}

const descPrefix = "Cairn OBS challenge"

// Description is how the rule describes itself in Cloudflare's dashboard.
func (c *Challenge) Description() string {
	return fmt.Sprintf("%s until %s; since %s; usual %d; hosts %s", descPrefix,
		c.Until.UTC().Format(time.RFC3339), c.Since.UTC().Format(time.RFC3339), c.Usual, strings.Join(c.Hosts, ","))
}

var exprHost = regexp.MustCompile(`http\.host eq "([^"]+)"`)

var descRe = regexp.MustCompile(`^` + descPrefix + ` until (\S+); since (\S+); usual (\d+); hosts (\S+)$`)

// parseDescription reads back what Description wrote.
func parseDescription(s string) (Challenge, bool) {
	m := descRe.FindStringSubmatch(s)
	if m == nil {
		return Challenge{}, false
	}
	until, err1 := time.Parse(time.RFC3339, m[1])
	since, err2 := time.Parse(time.RFC3339, m[2])
	usual, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return Challenge{}, false
	}
	return Challenge{Until: until, Since: since, Usual: usual, Hosts: strings.Split(m[4], ",")}, true
}

// Editor makes the calls that change a zone's custom rules, with the
// mitigation token. It shares the Watcher's API address and client.
type Editor struct {
	w   *Watcher
	cfg Mitigation
}

// Editor returns nil when no mitigation is set up.
func (w *Watcher) Editor() *Editor {
	if w.cfg.Mitigation == nil {
		return nil
	}
	return &Editor{w: w, cfg: *w.cfg.Mitigation}
}

// Config returns the mitigation settings in use.
func (e *Editor) Config() Mitigation { return e.cfg }

const phasePath = "/rulesets/phases/http_request_firewall_custom/entrypoint"

type rule struct {
	ID          string `json:"id,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Action      string `json:"action"`
	Expression  string `json:"expression"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
}

type ruleset struct {
	ID    string `json:"id"`
	Rules []rule `json:"rules"`
}

// call is get with a method and a JSON body. A 404 says so with errNotFound.
func (e *Editor) call(ctx context.Context, method, path string, body any, into any) error {
	token, err := readToken(e.cfg.TokenFile)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.w.cfg.API+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.w.client.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare %s %s: %w", method, path, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("cloudflare %s %s: HTTP %d, unreadable answer", method, path, resp.StatusCode)
	}
	if !env.Success {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if len(env.Errors) > 0 {
			msg = fmt.Sprintf("%s (code %d)", env.Errors[0].Message, env.Errors[0].Code)
		}
		return fmt.Errorf("cloudflare %s %s: %s", method, path, msg)
	}
	if into != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, into)
	}
	return nil
}

var errNotFound = errors.New("not found")

// ZoneID looks a zone up by name.
func (e *Editor) ZoneID(ctx context.Context, zone string) (string, error) {
	var zs []zoneRow
	if err := e.call(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(zone), nil, &zs); err != nil {
		return "", err
	}
	if len(zs) == 0 {
		return "", fmt.Errorf("cloudflare: the mitigation token can't see zone %s", zone)
	}
	return zs[0].ID, nil
}

// Read finds obs-beacond's rule in a zone; without one, RuleID is "".
func (e *Editor) Read(ctx context.Context, zone, zoneID string) (*Challenge, error) {
	var rs ruleset
	err := e.call(ctx, http.MethodGet, "/zones/"+zoneID+phasePath, nil, &rs)
	if errors.Is(err, errNotFound) {
		return &Challenge{Zone: zone, ZoneID: zoneID}, nil // no custom rules at all yet
	}
	if err != nil {
		return nil, err
	}
	for _, r := range rs.Rules {
		if r.Ref != RuleRef {
			continue
		}
		c, ok := parseDescription(r.Description)
		if !ok {
			// Someone edited the description: keep it on, from now, for the
			// hosts its expression names.
			c = Challenge{Since: time.Now(), Until: time.Now().Add(e.cfg.Lasts)}
			for _, m := range exprHost.FindAllStringSubmatch(r.Expression, -1) {
				c.Hosts = append(c.Hosts, m[1])
			}
		}
		c.Zone, c.ZoneID, c.RulesetID, c.RuleID, c.Enabled, c.Expr = zone, zoneID, rs.ID, r.ID, r.Enabled, r.Expression
		return &c, nil
	}
	return &Challenge{Zone: zone, ZoneID: zoneID, RulesetID: rs.ID}, nil
}

// Put adds the rule, or changes it when c.RuleID says it's there: its
// hosts, expression and times all come from c.
func (e *Editor) Put(ctx context.Context, c *Challenge) error {
	r := rule{Ref: RuleRef, Action: "managed_challenge", Expression: e.cfg.Expression(c.Hosts), Description: c.Description(), Enabled: true}
	switch {
	case c.RuleID != "":
		var rs ruleset
		if err := e.call(ctx, http.MethodPatch, "/zones/"+c.ZoneID+"/rulesets/"+c.RulesetID+"/rules/"+c.RuleID, r, &rs); err != nil {
			return err
		}
		c.Expr, c.Enabled = r.Expression, true
		return nil
	case c.RulesetID != "":
		var rs ruleset
		if err := e.call(ctx, http.MethodPost, "/zones/"+c.ZoneID+"/rulesets/"+c.RulesetID+"/rules", r, &rs); err != nil {
			return err
		}
		return c.found(rs, r)
	default:
		// The zone has no custom rules at all: making the entry point with
		// only ours replaces nothing.
		var rs ruleset
		if err := e.call(ctx, http.MethodPut, "/zones/"+c.ZoneID+phasePath, map[string]any{"rules": []rule{r}}, &rs); err != nil {
			return err
		}
		return c.found(rs, r)
	}
}

func (c *Challenge) found(rs ruleset, r rule) error {
	c.RulesetID = rs.ID
	for _, x := range rs.Rules {
		if x.Ref == RuleRef {
			c.RuleID, c.Expr, c.Enabled = x.ID, r.Expression, true
			return nil
		}
	}
	return errors.New("cloudflare: the rule was added but isn't in the answer")
}

// Delete takes the rule down.
func (e *Editor) Delete(ctx context.Context, c *Challenge) error {
	if c.RuleID == "" {
		return nil
	}
	err := e.call(ctx, http.MethodDelete, "/zones/"+c.ZoneID+"/rulesets/"+c.RulesetID+"/rules/"+c.RuleID, nil, nil)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	c.RuleID, c.Expr = "", ""
	return nil
}
