package manager

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"idp-browser/internal/proxy"
)

// Policy is what one tenant may do (platform design 8.3). The defaults are those of the design; a tenant that is not named in the
// file, and a file that does not say, mean no.
type Policy struct {
	Enabled bool
	// DenyHosts are the hosts its sessions may not reach, as the proxy has them: names, and *.suffix.
	DenyHosts []string
	deny      *proxy.HostList

	MemberConcurrent int   // sessions of one member at a time
	MemberDaily      int   // and in a UTC day
	Concurrent       int   // sessions of the tenant at a time; -1: one less than there are pods, and at least one
	Daily            int   // and in a UTC day
	DailyBytes       int64 // what they may load in a UTC day, both directions
	// Interval is the least time between two loads from one site.
	Interval time.Duration

	// Forms: its agents may fill in a form and submit it when the member has confirmed that (platform design browser-forms-design.md, F11).
	Forms                                                        bool
	SessionSubmissions, MemberDailySubmissions, DailySubmissions int // the last two in a UTC day, of a member and of the tenant
}

func defaultPolicy() Policy {
	return Policy{MemberConcurrent: 1, MemberDaily: 20, Concurrent: -1, Daily: 100, DailyBytes: 2 << 30, Interval: 2 * time.Second,
		SessionSubmissions: 10, MemberDailySubmissions: 20, DailySubmissions: 100}
}

// rawPolicy is the file's form of a Policy.
type rawPolicy struct {
	Enabled          bool         `yaml:"enabled"`
	DenyHosts        []string     `yaml:"denyHosts"`
	MemberConcurrent *wholeNumber `yaml:"memberConcurrentSessions"`
	MemberDaily      *wholeNumber `yaml:"memberDailySessions"`
	Concurrent       *wholeNumber `yaml:"concurrentSessions"`
	Daily            *wholeNumber `yaml:"dailySessions"`
	DailyBytes       *wholeNumber `yaml:"dailyBytes"`
	Interval         *wholeNumber `yaml:"siteIntervalMs"`

	Forms                  bool         `yaml:"forms"`
	SessionSubmissions     *wholeNumber `yaml:"sessionSubmissions"`
	MemberDailySubmissions *wholeNumber `yaml:"memberDailySubmissions"`
	DailySubmissions       *wholeNumber `yaml:"dailySubmissions"`
}

// wholeNumber is a number that must be written as a whole number: yaml.v3 would read 1.5 into an int as 1, and a limit that
// quietly becomes another one is worse than an error (as in idp-web's tenants file).
type wholeNumber int64

func (w *wholeNumber) UnmarshalYAML(n *yaml.Node) error {
	var v int64
	if n.Kind != yaml.ScalarNode || n.Tag != "!!int" || n.Decode(&v) != nil {
		return fmt.Errorf("line %d: %q is not a whole number", n.Line, n.Value)
	}
	*w = wholeNumber(v)
	return nil
}

// Tenants is the tenants file as loaded. Nil enables nobody.
type Tenants struct {
	def     Policy
	tenants map[string]Policy
}

// LoadTenants reads and checks the file at path. It is read once, at the start.
func LoadTenants(path string) (*Tenants, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseTenants(b)
}

// ParseTenants reads the YAML of the tenants file, in the shape of idp-web's: `default` and `tenants.<id>`, each entry whole (one
// that names a tenant takes nothing from the default). A key it does not know is an error: a misspelt denyHosts must not leave a
// host open without a word.
func ParseTenants(b []byte) (*Tenants, error) {
	var raw struct {
		Default *rawPolicy           `yaml:"default"`
		Tenants map[string]rawPolicy `yaml:"tenants"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the tenants file: %w", err)
	}
	t := &Tenants{def: defaultPolicy(), tenants: map[string]Policy{}}
	var err error
	if raw.Default != nil {
		if t.def, err = raw.Default.policy(); err != nil {
			return nil, fmt.Errorf("the tenants file, default: %w", err)
		}
	}
	for id, r := range raw.Tenants {
		if id == "" {
			return nil, errors.New("the tenants file: a tenant has an empty name")
		}
		if t.tenants[id], err = r.policy(); err != nil {
			return nil, fmt.Errorf("the tenants file, tenant %q: %w", id, err)
		}
	}
	return t, nil
}

func (r rawPolicy) policy() (Policy, error) {
	p := defaultPolicy()
	p.Enabled, p.DenyHosts, p.Forms = r.Enabled, r.DenyHosts, r.Forms
	var err error
	number := func(name string, w *wholeNumber, min, max int64, set func(int64)) {
		switch {
		case w == nil || err != nil:
		case int64(*w) < min || int64(*w) > max:
			err = fmt.Errorf("%s must be a whole number from %d to %d, not %d", name, min, max, *w)
		default:
			set(int64(*w))
		}
	}
	number("memberConcurrentSessions", r.MemberConcurrent, 1, 100, func(n int64) { p.MemberConcurrent = int(n) })
	number("memberDailySessions", r.MemberDaily, 0, 1_000_000, func(n int64) { p.MemberDaily = int(n) })
	number("concurrentSessions", r.Concurrent, 0, 1000, func(n int64) { p.Concurrent = int(n) })
	number("dailySessions", r.Daily, 0, 1_000_000, func(n int64) { p.Daily = int(n) })
	number("dailyBytes", r.DailyBytes, 0, 1<<50, func(n int64) { p.DailyBytes = n })
	// a call waits for the interval, and has a minute in all
	number("siteIntervalMs", r.Interval, 0, 10_000, func(n int64) { p.Interval = time.Duration(n) * time.Millisecond })
	number("sessionSubmissions", r.SessionSubmissions, 0, 1000, func(n int64) { p.SessionSubmissions = int(n) })
	number("memberDailySubmissions", r.MemberDailySubmissions, 0, 1_000_000, func(n int64) { p.MemberDailySubmissions = int(n) })
	number("dailySubmissions", r.DailySubmissions, 0, 1_000_000, func(n int64) { p.DailySubmissions = int(n) })
	if err != nil {
		return p, err
	}
	if p.deny, err = proxy.ParseHosts(r.DenyHosts); err != nil {
		return p, fmt.Errorf("denyHosts: %w", err)
	}
	return p, nil
}

// For is the policy of a tenant: its own entry, else the default, else a disabled one.
func (t *Tenants) For(tenant string) Policy {
	if t == nil {
		return defaultPolicy()
	}
	if p, ok := t.tenants[tenant]; ok {
		return p
	}
	return t.def
}

// Enabled is how many entries of the file turn browsing on, for the log of the start.
func (t *Tenants) Enabled() (n int) {
	if t == nil {
		return 0
	}
	if t.def.Enabled {
		n++
	}
	for _, p := range t.tenants {
		if p.Enabled {
			n++
		}
	}
	return n
}
