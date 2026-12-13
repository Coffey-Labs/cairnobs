package weblog

// Thresholds are obs-beacond.yaml's web_logs: when a host's web server
// logs become an alert. Zero values take the defaults.
type Thresholds struct {
	SurgeMin      int     `yaml:"surge_min"`      // requests in 15 minutes before it can be a surge; default 3000
	SurgeFactor   float64 `yaml:"surge_factor"`   // times the day before's average; default 5
	ErrorWarnPct  float64 `yaml:"error_warn_pct"` // share answered 5xx; default 5
	ErrorCritPct  float64 `yaml:"error_critical_pct"`
	ErrorMin      int     `yaml:"error_min"`      // fewer 5xx than this never alerts; default 50
	CritMin       int     `yaml:"crit_min"`       // crit lines of one message in 15 minutes before a warning; default 50
	AlertCritical int     `yaml:"alert_critical"` // alert lines of one message in 15 minutes that make it critical; default 100
}

// BaselineMinutes is how much of the day before must have been watched
// before a surge can be judged: six hours.
const BaselineMinutes = 6 * 60

// WithDefaults fills in what was left out.
func (t Thresholds) WithDefaults() Thresholds {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	deff := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&t.SurgeMin, 3000)
	deff(&t.SurgeFactor, 5)
	deff(&t.ErrorWarnPct, 5)
	deff(&t.ErrorCritPct, 25)
	def(&t.ErrorMin, 50)
	def(&t.CritMin, 50)
	def(&t.AlertCritical, 100)
	return t
}
