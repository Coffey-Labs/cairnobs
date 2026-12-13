package cloudflare

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// FakeRules stands in for Cloudflare's zones and custom-rules API, for
// tests of the mitigation in this package and obs-beacond's. Zones are
// named in Zones (name → ID); a zone's custom rules start as Rules holds
// them (no entry: the zone has none yet, and its entry point is a 404).
type FakeRules struct {
	Token string
	mu    sync.Mutex
	Zones map[string]string
	Rules map[string][]FakeRule // zone ID → its custom rules, in order
	// Replaced counts PUTs on an entry point that already existed: a PUT
	// replaces every rule, so obs-beacond must never make one.
	Replaced int
	Calls    []string // "METHOD path", in order
	next     int
}

// FakeRule is a rule as FakeRules keeps it.
type FakeRule struct {
	ID          string `json:"id"`
	Ref         string `json:"ref,omitempty"`
	Action      string `json:"action"`
	Expression  string `json:"expression"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
}

// Rule returns the zone's rule with ref; nil when there's none.
func (f *FakeRules) Rule(zoneID, ref string) *FakeRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.Rules[zoneID] {
		if r.Ref == ref {
			cp := r
			return &cp
		}
	}
	return nil
}

// Count is how many rules the zone has.
func (f *FakeRules) Count(zoneID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Rules[zoneID])
}

func (f *FakeRules) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, r.Method+" "+r.URL.Path)
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"success":false,"errors":[{"code":%d,"message":%q}]}`, code, msg)
	}
	if r.Header.Get("Authorization") != "Bearer "+f.Token {
		fail(403, "Invalid access token")
		return
	}
	ok := func(result any) {
		b, _ := json.Marshal(result)
		fmt.Fprintf(w, `{"success":true,"errors":[],"result":%s}`, b)
	}
	if r.URL.Path == "/zones" {
		var out []map[string]string
		if id, ok := f.Zones[r.URL.Query().Get("name")]; ok {
			out = append(out, map[string]string{"id": id, "name": r.URL.Query().Get("name")})
		}
		ok(out)
		return
	}
	// /zones/{id}/rulesets/phases/http_request_firewall_custom/entrypoint
	// /zones/{id}/rulesets/{rs}/rules[/{rule}]
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/zones/"), "/")
	if len(p) < 3 || p[1] != "rulesets" {
		fail(404, "no route")
		return
	}
	zid := p[0]
	rules, exists := f.Rules[zid]
	view := func() { ok(map[string]any{"id": "rs-" + zid, "rules": f.Rules[zid]}) }
	var in FakeRule
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut) {
		var body struct {
			FakeRule
			Rules []FakeRule `json:"rules"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(400, "bad JSON")
			return
		}
		in = body.FakeRule
		if r.Method == http.MethodPut {
			if exists {
				f.Replaced++
			}
			f.Rules[zid] = nil
			for _, x := range body.Rules {
				f.next++
				x.ID = fmt.Sprintf("rule-%d", f.next)
				f.Rules[zid] = append(f.Rules[zid], x)
			}
			view()
			return
		}
	}
	if p[2] == "phases" {
		if !exists {
			fail(404, "Could not find entrypoint ruleset in the http_request_firewall_custom phase")
			return
		}
		view()
		return
	}
	if !exists || p[2] != "rs-"+zid || len(p) < 4 || p[3] != "rules" {
		fail(404, "no such ruleset")
		return
	}
	switch {
	case r.Method == http.MethodPost && len(p) == 4:
		if len(rules) >= 5 {
			fail(400, "exceeded maximum number of rules in the phase http_request_firewall_custom: 5 out of 5")
			return
		}
		f.next++
		in.ID = fmt.Sprintf("rule-%d", f.next)
		f.Rules[zid] = append(rules, in)
		view()
	case len(p) == 5:
		i := -1
		for j, x := range rules {
			if x.ID == p[4] {
				i = j
			}
		}
		if i < 0 {
			fail(404, "no such rule")
			return
		}
		switch r.Method {
		case http.MethodPatch:
			in.ID = rules[i].ID
			rules[i] = in
		case http.MethodDelete:
			f.Rules[zid] = append(rules[:i:i], rules[i+1:]...)
		default:
			fail(405, "method")
			return
		}
		view()
	default:
		fail(405, "method")
	}
}
