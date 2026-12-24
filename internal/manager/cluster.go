package manager

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"idp-browser/internal/kube"
)

// The pods on Kubernetes (batch L2-3b; platform design 2 and 8b, ADR-0001 D34 to D36, D39). A Deployment makes them and this process deletes them: after
// their session, and when they will never have one. What it believes of a pod is what the API says of it (its identity, its address, whether the
// kubelet finds it ready) and what it has done with it itself.

const (
	tidyEvery  = 5 * time.Second
	tidyLatest = 30 * time.Second // the longest wait after a failure
)

// Cluster is the session pods in one namespace of Kubernetes: the second implementation of Pods.
type Cluster struct {
	API      *kube.Client
	Port     int           // of a pod's messages
	NotReady time.Duration // how long a pod may be there without being ready: longer than a node needs to get the image

	mu sync.Mutex
	// before are the pods of the first list that are not deleted yet. The manager that knew which of them had a session is gone, so none of them
	// gets one; a pod that is made later is not in it. begun: the first list is complete, and so is before.
	before map[string]bool
	begun  bool
	since  map[string]time.Time // when a pod was seen first without being ready, by this process's clock
	asked  bool                 // the API was asked at all
	failed bool                 // the last time, it did not answer or refused
	wait   int                  // how many pods are not ready
}

var (
	errBefore = errors.New("the session pods that were there before this start are not all deleted yet")
	errAPI    = errors.New("the cluster API does not answer, or refuses: there are no new sessions")
	errMany   = errors.New("more session pods than one answer of the cluster API holds")
)

// List is the pods that run, are ready, and are not on their way out. There are none before the first list has been dealt with.
func (c *Cluster) List(ctx context.Context) ([]Pod, error) {
	if !c.through() {
		return nil, errBefore
	}
	pods, more, err := c.API.List(ctx)
	if err == nil && more {
		err = errMany
	}
	if err != nil {
		return nil, err
	}
	var out []Pod
	for _, p := range pods {
		if p.Running && p.Ready && !p.Going && p.IP.IsValid() {
			out = append(out, Pod{ID: p.UID, Name: p.Name, Addr: net.JoinHostPort(p.IP.String(), strconv.Itoa(c.Port))})
		}
	}
	return out, nil
}

// Retire deletes the pod, at once, and only if its name is still its own.
func (c *Cluster) Retire(ctx context.Context, p Pod) error { return c.API.Remove(ctx, p.Name, p.ID) }

// through: of the pods that were there at the start none is left.
func (c *Cluster) through() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.begun && len(c.before) == 0
}

func (c *Cluster) ready() error {
	c.mu.Lock()
	failed := c.failed
	c.mu.Unlock()
	switch {
	case failed:
		return errAPI
	case !c.through():
		return errBefore
	}
	return nil
}

// gauges are for the metrics: up is 1 when the API did what it was asked the last time, wait is how many pods are not ready.
func (c *Cluster) gauges() (up, wait int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.asked && !c.failed {
		up = 1
	}
	return up, c.wait
}

// beforeStart is why a pod of the first list is deleted; the other reasons are fates.
const beforeStart = "before_start"

// doomed is a pod that is to be deleted, and why: a label of the metrics.
type doomed struct {
	pod Pod
	why string
}

// judge says which of the pods have to go. fates is what the manager has done with them. A pod that is on its way out is left alone, one of before
// excepted, and so is one that a session has: a page that takes all of the processor makes it look unready.
func (c *Cluster) judge(pods []kube.Pod, more bool, now time.Time, fates map[string]fate) (out []doomed) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.before == nil {
		c.before, c.since = map[string]bool{}, map[string]time.Time{}
	}
	if !c.begun {
		for _, p := range pods {
			c.before[p.UID] = true
		}
		c.begun = !more
	}
	c.wait = 0
	listed := map[string]bool{}
	for _, p := range pods {
		listed[p.UID] = true
		why := ""
		switch f := fates[p.UID]; {
		case c.before[p.UID]:
			why = beforeStart
		case p.Going || f == inUse:
		case f != "":
			why = string(f)
		case p.Running && p.Ready:
			delete(c.since, p.UID)
		default:
			at, seen := c.since[p.UID]
			if !seen {
				at = now
				c.since[p.UID] = now
			}
			if now.Sub(at) >= c.NotReady {
				why = string(unready)
			} else {
				c.wait++
			}
		}
		if why != "" {
			out = append(out, doomed{Pod{ID: p.UID, Name: p.Name}, why})
		}
	}
	if !more {
		for id := range c.before {
			if !listed[id] { // it went by itself
				delete(c.before, id)
			}
		}
		for id := range c.since {
			if !listed[id] {
				delete(c.since, id)
			}
		}
	}
	return out
}

// fate is what the manager has done with a pod. One without a fate can still have a session.
type fate string

const (
	inUse    fate = "in_use" // a session has it, or is being ended
	usedUp   fate = "used"   // it was sent a claim, whatever became of that
	stranger fate = Stranger // it said that it is another than the API says
	unready  fate = "not_ready"
)

// forbid keeps a pod that was not ready for too long from being given out, unless a session has got it in this moment.
func (m *Manager) forbid(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.used[id] == "" {
		m.used[id] = unready
	}
	return m.used[id] == unready
}

// tidy deletes the pods that no session may use, and remembers whether the API lets it.
func (m *Manager) tidy(ctx context.Context) error {
	err := errors.New("a panic")
	defer func() {
		m.cluster.mu.Lock()
		m.cluster.asked, m.cluster.failed = true, err != nil
		m.cluster.mu.Unlock()
	}()
	err = m.tidyUp(ctx)
	return err
}

func (m *Manager) tidyUp(ctx context.Context) (failed error) {
	c := m.cluster
	ctx, cancel := context.WithTimeout(ctx, m.wait.round)
	defer cancel()
	m.mu.Lock()
	fates := maps.Clone(m.used) // before the list is asked for: of what was done with a pod since, it cannot know
	m.mu.Unlock()
	asked, done := context.WithTimeout(ctx, m.wait.list)
	defer done()
	pods, more, err := c.API.List(asked)
	if err != nil {
		m.apiFailed("the session pods cannot be listed", err)
		return err
	}
	if !more {
		m.miss(pods, fates)
	}
	for _, d := range c.judge(pods, more, m.now(), fates) {
		if d.why == string(unready) && !m.forbid(d.pod.ID) {
			continue
		}
		late, done := context.WithTimeout(ctx, m.wait.retire)
		err := c.Retire(late, d.pod)
		done()
		if err != nil {
			m.apiFailed("a session pod was not deleted", err, "pod", d.pod.ID, "name", d.pod.Name, "reason", d.why)
			failed = err
			if ctx.Err() != nil {
				return failed
			}
			continue
		}
		c.mu.Lock()
		delete(c.before, d.pod.ID)
		c.mu.Unlock()
		m.deleted(d.pod, d.why)
	}
	return failed
}

// miss marks the sessions whose pod is not among all the pods there are, or has ended, or is on its way out: nothing is sent to such a pod any
// more, and the session ends when nobody uses it (expired). A call under way is not cut off: it gets its answer from the pod, or none. Only a
// pod that had its session before the list was asked for can be missed.
func (m *Manager) miss(pods []kube.Pod, fates map[string]fate) {
	there := map[string]bool{}
	for _, p := range pods {
		there[p.UID] = p.Running && !p.Going
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if fates[s.pod.ID] == inUse && !there[s.pod.ID] {
			s.lost = podGone
		}
	}
}

func (m *Manager) deleted(p Pod, why string) {
	m.count.add("pods_deleted_total", "reason", why)
	m.log.Info("a session pod was deleted", "pod", p.ID, "name", p.Name, "reason", why)
}

// apiFailed logs a call of the cluster API that failed, and counts it.
func (m *Manager) apiFailed(what string, err error, more ...any) {
	if f := (*kube.Failure)(nil); errors.As(err, &f) {
		m.count.add("cluster_api_failures_total", "call", f.Call)
	}
	m.log.Error(what, append(more, "err", err)...)
}

// keep tidies up until ctx is done: every few seconds, and after a failure soon, then later and later.
func (m *Manager) keep(ctx context.Context) {
	for failures := 0; ; {
		err := errors.New("a panic")
		m.guard("tidy", func() { err = m.tidy(ctx) })
		wait := tidyEvery
		if err == nil {
			failures = 0
		} else {
			wait = min(time.Second<<failures, tidyLatest)
			failures = min(failures+1, 10)
		}
		if m.sleep(ctx, wait) != nil {
			return
		}
	}
}

// proxyAddress is the egress proxy as a pod is told it. The pods on Kubernetes ask no name server (their network policy has the proxy and nothing
// else), so a name is looked up here, for every claim: the proxy's Service may have been made anew. In compose the pods know the name, and it may
// lead to another address for them than for this process.
func (m *Manager) proxyAddress(ctx context.Context) (string, error) {
	host, port, _ := net.SplitHostPort(m.cfg.Proxy)
	if _, err := netip.ParseAddr(host); err == nil || m.cluster == nil {
		return m.cfg.Proxy, nil
	}
	ctx, cancel := context.WithTimeout(ctx, m.wait.name)
	defer cancel()
	ips, err := m.resolve(ctx, "ip", host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", errors.New("the proxy's name has no address")
	}
	ip := ips[0].Unmap()
	for _, other := range ips {
		if other = other.Unmap(); !ip.Is4() && other.Is4() { // the policies are written for IPv4
			ip = other
		}
	}
	return net.JoinHostPort(ip.String(), port), nil
}
