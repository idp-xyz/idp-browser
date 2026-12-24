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

// add counts one; labels are name, value, name, value.
func (c *counters) add(name string, labels ...string) {
	var l []string
	for i := 0; i+1 < len(labels); i += 2 {
		l = append(l, fmt.Sprintf("%s=%q", labels[i], labels[i+1]))
	}
	if len(l) > 0 {
		name += "{" + strings.Join(l, ",") + "}"
	}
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
	c := &m.count
	c.mu.Lock()
	defer c.mu.Unlock()
	const prefix = "idp_browser_sessions_"
	fmt.Fprintf(w, "%slive %d\n", prefix, live)
	for _, s := range []string{wire.Fresh, wire.Claimed, wire.Ended, Silent, Stranger, Twice} {
		fmt.Fprintf(w, "%spods{state=%q} %d\n", prefix, s, c.state[s])
	}
	lines := map[string]int64{"already_claimed_total": 0, "budget_refused_total": 0, "windows_opened_total": 0, "panics_total": 0} // there from the start, for the alerts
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
