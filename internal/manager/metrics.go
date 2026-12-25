package manager

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	wire "idp-browser/internal/sessionwire"
)

// counters are the metrics, by what a line of the Prometheus text format begins with. No label holds anything that came from outside:
// tools, codes and states are this program's words.
type counters struct {
	mu    sync.Mutex
	n     map[string]int64
	state map[string]int // pods by state, as of the last look
}

// series is what a line begins with; labels are name, value, name, value.
func series(name string, labels ...string) string {
	var l []string
	for i := 0; i+1 < len(labels); i += 2 {
		l = append(l, fmt.Sprintf("%s=%q", labels[i], labels[i+1]))
	}
	if len(l) > 0 {
		name += "{" + strings.Join(l, ",") + "}"
	}
	return name
}

// The counters that are there from the start, for the alerts (docs/RUNBOOK.md 6): the first time would be no increase otherwise.
var (
	countedAlways = []string{series("already_claimed_total"), series("budget_refused_total"), series("windows_opened_total"), series("panics_total"),
		series("pods_refused_total", "reason", Stranger), series("pods_refused_total", "reason", Twice),
		series("claims_total", "outcome", "ok"), series("claims_total", "outcome", "failed"), series("claims_total", "outcome", string(wire.AlreadyClaimed)),
		series("refused_total", "reason", string(cCapacity)), series("refused_total", "reason", string(cProxy)), series("refused_total", "reason", string(cPodFailed)),
		series("ended_total", "why", podGone), series("ended_total", "why", Stranger),
		series("forms_total", "outcome", "sent"), series("forms_total", "outcome", string(cSentUnknown))}
	countedOnKubernetes = []string{series("pods_deleted_total", "reason", beforeStart), series("pods_deleted_total", "reason", string(usedUp)),
		series("pods_deleted_total", "reason", string(stranger)), series("pods_deleted_total", "reason", string(unready)),
		series("cluster_api_failures_total", "call", "list"), series("cluster_api_failures_total", "call", "get"), series("cluster_api_failures_total", "call", "delete")}
)

// add counts one.
func (c *counters) add(name string, labels ...string) {
	name = series(name, labels...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int64{}
	}
	c.n[name]++
}

func (c *counters) pods(list []Pod) {
	state := map[string]int{}
	for _, p := range list {
		state[p.State]++
	}
	c.mu.Lock()
	c.state = state
	c.mu.Unlock()
}

// WriteMetrics writes the metrics in the Prometheus text format.
func (m *Manager) WriteMetrics(w io.Writer) {
	m.mu.Lock()
	live := len(m.sessions)
	m.mu.Unlock()
	var up, wait int
	if m.cluster != nil { // before the counters are locked: its lock is held while others are taken
		up, wait = m.cluster.gauges()
	}
	c := &m.count
	c.mu.Lock()
	defer c.mu.Unlock()
	const prefix = "idp_browser_sessions_"
	fmt.Fprintf(w, "%slive %d\n", prefix, live)
	for _, s := range []string{wire.Fresh, wire.Claimed, wire.Ended, Silent, Stranger, Twice} {
		fmt.Fprintf(w, "%spods{state=%q} %d\n", prefix, s, c.state[s])
	}
	lines := map[string]int64{}
	for _, k := range countedAlways {
		lines[k] = 0
	}
	if m.cluster != nil {
		fmt.Fprintf(w, "%scluster_api_up %d\n%spods_not_ready %d\n", prefix, up, prefix, wait)
		for _, k := range countedOnKubernetes {
			lines[k] = 0
		}
	}
	for k, v := range c.n {
		lines[k] = v
	}
	names := make([]string, 0, len(lines))
	for k := range lines {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(w, "%s%s %d\n", prefix, k, lines[k])
	}
}
