package manager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-browser/internal/kube"
	"idp-browser/internal/kube/kubetest"
	wire "idp-browser/internal/sessionwire"
)

// The pods on Kubernetes: a fake API that lets through what the Role lets through, and the fake pods of the rig behind the addresses it
// names. What was there before the manager started is no longer there in most tests: newCluster has the first list behind it.

const notReady = 3 * time.Minute

var lastIP atomic.Int64

// join makes a pod answer at an address of its own, as a pod with this name and identity, and tells the API of it.
func (r *rig) join(p *fakePod, name, uid string) kubetest.Pod {
	n := lastIP.Add(1)
	return r.joinAt(p, name, uid, fmt.Sprintf("10.1.%d.%d", n/250, n%250+1))
}

func (r *rig) joinAt(p *fakePod, name, uid, ip string) kubetest.Pod {
	l, _ := inMemory.Load(p.addr)
	inMemory.Store(ip+":8591", l)
	p.mu.Lock()
	p.id, p.restarts = uid, false // a pod has one session, and its container does not start again on what that left
	p.verify = &wire.Verifier{Key: p.key, Pod: uid}
	p.mu.Unlock()
	k := kubetest.Pod{Name: name, UID: uid, IP: ip}
	r.api.Do(func() { r.api.Pods = append(r.api.Pods, k) })
	return k
}

// onKubernetes puts the pods of the rig on a cluster.
func (r *rig) onKubernetes() Pods {
	r.api = kubetest.New(r.t)
	for i, p := range r.pods {
		r.join(p, fmt.Sprint("session-", i+1), fmt.Sprintf("uid-%04d", i+1))
	}
	api, err := kube.New(r.api.Host(), r.api.Port(), r.api.Dir, kubetest.Namespace, kubetest.Selector)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(r.api.Check)
	return &Cluster{API: api, Port: 8591, NotReady: notReady}
}

// add is a pod that the Deployment has made: it runs and is ready.
func (r *rig) add(name, uid string) *fakePod {
	p := newPod(r, name, r.key)
	r.join(p, name, uid)
	r.pods = append(r.pods, p)
	return p
}

// addAt is a pod that has got an address that another one had.
func (r *rig) addAt(name, uid, ip string) *fakePod {
	p := newPod(r, name, r.key)
	r.joinAt(p, name, uid, ip)
	r.pods = append(r.pods, p)
	return p
}

// gone takes a pod away, from the API and from its address, as when its node has failed.
func (r *rig) gone(name string) (ip string) {
	r.api.Do(func() {
		i := slices.IndexFunc(r.api.Pods, func(p kubetest.Pod) bool { return p.Name == name })
		ip = r.api.Pods[i].IP
		r.api.Pods = slices.Delete(slices.Clone(r.api.Pods), i, i+1)
	})
	nobody := &listener{addr: ip, conns: make(chan net.Conn), done: make(chan struct{})}
	nobody.Close()
	inMemory.Store(ip+":8591", nobody)
	return ip
}

// newCluster is a manager whose first list is behind it, with pods that were made after that: session-1, session-2, ...
func newCluster(t *testing.T, n int, o options) *rig {
	t.Helper()
	o.cluster = true
	r := newRig(t, o)
	r.pods = nil
	r.api.Do(func() { r.api.Pods = nil })
	r.tidy(true)
	for i := range n {
		r.add(fmt.Sprint("session-", i+1), fmt.Sprintf("uid-%04d", i+1))
	}
	r.api.Did()
	r.did()
	return r
}

func (r *rig) tidy(ok bool) {
	r.t.Helper()
	if err := r.m.tidy(r.t.Context()); (err == nil) != ok {
		r.t.Errorf("tidying up: %v", err)
	}
}

// change changes a pod of the API.
func (r *rig) change(name string, f func(p *kubetest.Pod)) {
	r.api.Do(func() {
		for i := range r.api.Pods {
			if r.api.Pods[i].Name == name {
				f(&r.api.Pods[i])
			}
		}
	})
}

// deleted is what the API was asked to delete since the last time.
func (r *rig) deleted() (out []string) {
	for _, c := range r.api.Did() {
		if d, ok := strings.CutPrefix(c, "delete "); ok {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}

func (r *rig) wantDeleted(name string, want ...string) {
	r.t.Helper()
	if got := r.deleted(); !slices.Equal(got, want) {
		r.t.Errorf("%s: deleted %q, want %q", name, got, want)
	}
}

func (r *rig) wantMetric(name string, lines ...string) {
	r.t.Helper()
	m := "\n" + r.metrics()
	for _, l := range lines {
		if !strings.Contains(m, "\nidp_browser_sessions_"+l+"\n") {
			r.t.Errorf("%s: no %q in\n%s", name, l, m)
		}
	}
}

func (r *rig) notReady(name, why string) {
	r.t.Helper()
	if err := r.m.Ready(r.t.Context()); err == nil || !strings.Contains(err.Error(), why) {
		r.t.Errorf("%s: ready: %v", name, err)
	}
}

func (r *rig) isReady(name string) {
	r.t.Helper()
	if err := r.m.Ready(r.t.Context()); err != nil {
		r.t.Errorf("%s: %v", name, err)
	}
}

// refuseCalls makes the API refuse the calls that begin so.
func (r *rig) refuseCalls(status int, beginning ...string) {
	r.api.Do(func() {
		r.api.Instead = func(w http.ResponseWriter, call string) bool {
			for _, b := range beginning {
				if strings.HasPrefix(call, b) {
					kubetest.Refuse(w, status, "Forbidden")
					return true
				}
			}
			return false
		}
	})
}

func (r *rig) allowCalls() { r.api.Do(func() { r.api.Instead = nil }) }

var address = map[string]any{"url": alpha}

// Which of the pods that are there at the start have had a session, nobody can say any more: the manager's memory of it is gone, and
// their own word is not taken.
func TestEveryPodOfTheFirstListIsDeletedBeforeAnySession(t *testing.T) {
	r := newRig(t, options{cluster: true, pods: 2})
	r.api.Do(func() {
		r.api.Pods = append(r.api.Pods,
			kubetest.Pod{Name: "starting", UID: "uid-start", IP: "10.9.0.1", NotReady: true},
			kubetest.Pod{Name: "pending", UID: "uid-pending", Phase: "Pending", NotReady: true},
			kubetest.Pod{Name: "failed", UID: "uid-failed", Phase: "Failed", NotReady: true},
			kubetest.Pod{Name: "going", UID: "uid-going", IP: "10.9.0.2", Terminating: true},
			kubetest.Pod{Name: "renderer", UID: "uid-other", IP: "10.9.0.3", Component: "renderer"})
	})
	r.notReady("before the first list", "not all deleted")
	r.refused("browser_open", address, cCapacity)
	r.expect("before the first list")
	r.wantDeleted("before the first list")

	r.refuseCalls(403, "list")
	r.tidy(false)
	r.notReady("the first list refused", "cluster API")
	r.refused("browser_open", address, cCapacity)

	r.refuseCalls(500, "delete session-2")
	r.tidy(false)
	r.wantDeleted("one is not deleted", "failed uid-failed", "going uid-going", "pending uid-pending", "session-1 uid-0001", "session-2 uid-0002", "starting uid-start")
	r.notReady("one is left", "cluster API")
	r.add("new-1", "uid-new-1") // the Deployment has made one meanwhile: it was not in the first list
	r.refused("browser_open", address, cCapacity)

	r.allowCalls()
	r.did()
	r.tidy(true)
	r.wantDeleted("the one that was left, and no other", "session-2 uid-0002")
	r.isReady("after the first list")
	if names := r.api.Names(); !slices.Equal(names, []string{"renderer", "new-1"}) {
		t.Errorf("left: %v", names)
	}
	for _, p := range r.pods[:2] {
		if p.asked != 0 {
			t.Errorf("%s of before was asked who it is", p.name)
		}
	}
	r.open()
	r.expect("the first session", "health", "register", "new-1 claim", "window(new page)", "new-1 open", "window closed")
	r.wantMetric("the first list", `pods_deleted_total{reason="before_start"} 6`, "cluster_api_up 1")
	r.tidy(true)
	r.wantDeleted("nothing is of before any more")
}

func TestAFirstListInSeveralAnswersIsAllOfThem(t *testing.T) {
	r := newRig(t, options{cluster: true, pods: 5})
	r.api.Do(func() { r.api.Page = 2 })
	r.tidy(true)
	r.notReady("two of five", "not all deleted")
	r.refused("browser_open", address, cCapacity)
	r.tidy(true)
	r.notReady("four of five", "not all deleted")
	r.tidy(true)
	r.isReady("all")
	if names := r.api.Names(); len(names) != 0 {
		t.Errorf("left: %v", names)
	}
	// later there cannot be that many: it is not guessed which are missing
	for i := range 3 {
		r.add(fmt.Sprint("new-", i), fmt.Sprint("uid-new-", i))
	}
	r.refused("browser_open", address, cCapacity)
}

// The node of one of them fails, or somebody deletes it: nobody waits for it.
func TestAPodOfBeforeThatWentByItselfIsNotWaitedFor(t *testing.T) {
	r := newRig(t, options{cluster: true, pods: 2})
	r.refuseCalls(500, "delete session-2")
	r.tidy(false)
	r.notReady("one is left", "cluster API")
	r.allowCalls()
	r.gone("session-2")
	r.tidy(true)
	r.isReady("it has gone")
	r.wantMetric("it has gone", `pods_deleted_total{reason="before_start"} 1`)
}

func TestAPodIsDeletedAfterItsSessionAndItsNameIsNoIdentity(t *testing.T) {
	r := newCluster(t, 2, options{})
	s := r.open()
	r.api.Did()
	r.did()
	r.tidy(true)
	r.wantDeleted("a pod that is in use")
	r.do("browser_close", of(s))
	r.expect("the end", "finish", "session-1 close")
	r.wantDeleted("a pod that was used", "session-1 uid-0001")
	r.wantMetric("a pod that was used", `pods_deleted_total{reason="used"} 1`)

	// another pod has the name by the time the session is over
	s = r.open()
	r.change("session-2", func(p *kubetest.Pod) { p.UID = "uid-later" })
	r.do("browser_close", of(s))
	r.wantDeleted("the name again", "session-2 uid-0002")
	if names := r.api.Names(); !slices.Equal(names, []string{"session-2"}) {
		t.Errorf("left: %v", names)
	}
}

func TestAPodThatIsBeingDeletedIsLeftAlone(t *testing.T) {
	r := newCluster(t, 1, options{})
	s := r.open()
	r.api.Did()
	r.api.Do(func() {
		r.api.Late = func(string) {
			r.api.Do(func() { r.api.Late = nil })
			r.tidy(true)
		}
	})
	r.do("browser_close", of(s))
	r.wantDeleted("once", "session-1 uid-0001")
	r.wantMetric("once", `pods_deleted_total{reason="used"} 1`)
}

func TestAUsedPodThatIsStillThereIsNotUsedAgainAndIsDeletedLater(t *testing.T) {
	r := newCluster(t, 1, options{})
	r.refuseCalls(403, "delete")
	r.do("browser_close", of(r.open()))
	r.pods[0].mu.Lock()
	r.pods[0].state = wire.Fresh // what it says of itself
	r.pods[0].mu.Unlock()
	r.did()
	r.refused("browser_open", address, cCapacity)
	r.expect("a used pod")
	r.tidy(false)
	r.notReady("the API refuses", "cluster API")
	r.wantMetric("the API refuses", `cluster_api_failures_total{call="delete"} 2`, "cluster_api_up 0")
	r.api.Did()
	r.allowCalls()
	r.tidy(true)
	r.wantDeleted("the API is there again", "session-1 uid-0001")
	r.isReady("the API is there again")
	r.wantMetric("the API is there again", `pods_deleted_total{reason="used"} 1`, "cluster_api_up 1")
}

// A pod whose container was killed before any claim has the browser's files in it, and never becomes ready again.
func TestAPodThatDoesNotBecomeReadyIsDeleted(t *testing.T) {
	r := newCluster(t, 3, options{})
	r.change("session-1", func(p *kubetest.Pod) { p.NotReady = true })
	r.change("session-2", func(p *kubetest.Pod) { p.Phase, p.NotReady, p.IP = "Pending", true, "" })
	r.tidy(true)
	r.later(notReady - time.Second)
	r.change("session-2", func(p *kubetest.Pod) { p.Phase, p.NotReady, p.IP = "", false, "10.9.1.2" })
	r.tidy(true)
	r.wantMetric("two are not ready for long", "pods_not_ready 1")
	r.change("session-2", func(p *kubetest.Pod) { p.NotReady = true }) // it was ready in between
	r.tidy(true)
	r.wantDeleted("not long enough")
	r.later(time.Second)
	r.tidy(true)
	r.wantDeleted("long enough", "session-1 uid-0001")
	r.later(notReady - 2*time.Second)
	r.tidy(true)
	r.wantDeleted("the other one, not yet")
	r.later(2 * time.Second)
	r.tidy(true)
	r.wantDeleted("the other one", "session-2 uid-0002")
	r.wantMetric("both", `pods_deleted_total{reason="not_ready"} 2`, "pods_not_ready 0")
	if names := r.api.Names(); !slices.Equal(names, []string{"session-3"}) {
		t.Errorf("left: %v", names)
	}

	// a session keeps its pod, however busy its page makes it
	s := r.open()
	r.change("session-3", func(p *kubetest.Pod) { p.NotReady = true })
	r.api.Did()
	r.tidy(true)
	r.later(2 * notReady)
	r.tidy(true)
	r.wantDeleted("a pod in use")
	r.do("browser_snapshot", of(s))
	// and the time does not count when it is free: it is used
	r.do("browser_close", of(s))
	r.wantDeleted("after its session", "session-3 uid-0003")
}

// What has ended does not become ready either, whatever its condition still says. And what goes by itself is forgotten.
func TestAPodThatHasEndedIsDeletedLikeOneThatIsNotReady(t *testing.T) {
	r := newCluster(t, 2, options{})
	r.change("session-1", func(p *kubetest.Pod) { p.Phase = "Failed" })
	r.change("session-2", func(p *kubetest.Pod) { p.NotReady = true })
	r.tidy(true)
	r.wantMetric("both", "pods_not_ready 2")
	r.gone("session-2")
	r.later(notReady)
	r.tidy(true)
	r.wantDeleted("the one that is there", "session-1 uid-0001")
	r.tidy(true)
	if c := r.m.cluster; len(c.since) != 0 {
		t.Errorf("remembered for good: %v", c.since)
	}
}

// Between the decision to delete a pod and its deletion somebody may ask for one.
func TestAPodThatIsToBeDeletedIsNotGivenOut(t *testing.T) {
	r := newCluster(t, 2, options{})
	r.change("session-1", func(p *kubetest.Pod) { p.NotReady = true })
	r.tidy(true)
	r.later(notReady)
	r.refuseCalls(500, "delete")
	r.tidy(false)
	r.change("session-1", func(p *kubetest.Pod) { p.NotReady = false }) // after all
	r.open()
	if did := strings.Join(r.did(), " "); !strings.Contains(did, "session-2 claim") {
		t.Errorf("which pod: %s", did)
	}
	if r.m.forbid("uid-0002") {
		t.Error("a pod that a session has got meanwhile would be deleted")
	}
	r.api.Did()
	r.allowCalls()
	r.tidy(true)
	r.wantDeleted("later", "session-1 uid-0001")
	r.wantMetric("later", `pods_deleted_total{reason="not_ready"} 1`)
}

func TestPodsThatCannotBeWhatTheyAreAreDeleted(t *testing.T) {
	r := newCluster(t, 2, options{})
	r.pods[0].mu.Lock()
	r.pods[0].id = "uid-of-another"
	r.pods[0].mu.Unlock()
	r.pods[1].set(wire.PathClaim, func(w http.ResponseWriter, _ []byte) bool {
		w.WriteHeader(wire.HTTPStatus(wire.AlreadyClaimed))
		fmt.Fprintf(w, `{"error":{"code":%q}}`, wire.AlreadyClaimed)
		return true
	})
	r.refused("browser_open", address, cCapacity)
	r.wantDeleted("one that was claimed by somebody", "session-2 uid-0002")
	r.tidy(true)
	r.wantDeleted("one that says it is another", "session-1 uid-0001")
	r.wantMetric("both", `pods_deleted_total{reason="stranger"} 1`, `pods_deleted_total{reason="used"} 1`, "already_claimed_total 1", `pods_refused_total{reason="stranger"} 1`)
}

func TestAPodThatIsGoingOrNotReadyIsNoCapacity(t *testing.T) {
	r := newCluster(t, 7, options{tenants: "tenants: {acme: {enabled: true, memberConcurrentSessions: 9}}"})
	r.change("session-1", func(p *kubetest.Pod) { p.Terminating = true })
	r.change("session-2", func(p *kubetest.Pod) { p.NotReady = true })
	r.change("session-3", func(p *kubetest.Pod) { p.Phase, p.IP = "Pending", "" })
	r.change("session-6", func(p *kubetest.Pod) { p.Phase = "Failed" }) // its condition is what it was
	r.change("session-7", func(p *kubetest.Pod) { p.IP = "" })
	r.open()
	if did := strings.Join(r.did(), " "); !strings.Contains(did, "session-4 claim") {
		t.Errorf("which pod: %s", did)
	}
	r.refused("browser_open", address, cCapacity) // two pods: a tenant has one
	r.later(2 * notReady)
	r.api.Did()
	r.tidy(true)
	r.later(notReady)
	r.tidy(true)
	if d := strings.Join(r.deleted(), ","); strings.Contains(d, "session-1 ") {
		t.Errorf("a pod that is on its way out was deleted again: %s", d)
	}
}

// A pod can take long to go, when something holds it: it is deleted once and counted once, whatever the reason was.
func TestAPodThatIsOnItsWayOutIsNotDeletedAgain(t *testing.T) {
	r := newCluster(t, 3, options{})
	for _, name := range []string{"session-1", "session-2", "session-3"} {
		r.change(name, func(p *kubetest.Pod) { p.Finalizer = true })
	}
	r.pods[1].mu.Lock()
	r.pods[1].id = "uid-of-another"
	r.pods[1].mu.Unlock()
	r.change("session-3", func(p *kubetest.Pod) { p.NotReady = true })
	r.tidy(true)
	r.do("browser_close", of(r.open()))
	r.later(notReady)
	r.tidy(true)
	r.wantDeleted("one that was used, one that says it is another, one that is not ready", "session-1 uid-0001", "session-2 uid-0002", "session-3 uid-0003")
	r.later(2 * notReady)
	r.tidy(true)
	r.tidy(true)
	r.wantDeleted("all three are going")
	r.wantMetric("all three are going", `pods_deleted_total{reason="used"} 1`, `pods_deleted_total{reason="stranger"} 1`, `pods_deleted_total{reason="not_ready"} 1`, "pods_not_ready 0")
	if names := r.api.Names(); len(names) != 3 {
		t.Errorf("there are only %v", names)
	}
}

// Without the API no used pod can be taken away and no new one seen: there are no new sessions. The ones there are go on.
func TestWithoutTheClusterAPIThereAreNoNewSessions(t *testing.T) {
	r := newCluster(t, 2, options{})
	s := r.open()
	was := r.api.Names()
	r.refuseCalls(503, "")
	r.refusedFor("other", "bob", "browser_open", address, cCapacity)
	r.do("browser_snapshot", of(s))
	r.do("browser_follow", of(s, "ref", "e1"))
	r.do("browser_close", of(s))
	r.tidy(false)
	r.notReady("refused", "cluster API")
	r.wantMetric("refused", `cluster_api_failures_total{call="list"} 2`, `cluster_api_failures_total{call="delete"} 1`, "cluster_api_up 0", `refused_total{reason="capacity"} 1`)
	if now := r.api.Names(); !slices.Equal(was, now) {
		t.Errorf("%v", now)
	}
	r.allowCalls()
	r.openFor("other", "bob")
	r.api.Stop()
	r.refusedFor("other", "cay", "browser_open", address, cCapacity)
	r.tidy(false)
	r.notReady("nobody there", "cluster API")
	if log := r.log.String(); strings.Contains(log, "token-1") {
		t.Error("the token is in the log")
	}
}

func TestTheClusterAPIIsAskedAgainWithBackoff(t *testing.T) {
	r := newCluster(t, 1, options{})
	r.refuseCalls(503, "list")
	var waits []time.Duration
	ctx, cancel := context.WithCancel(t.Context())
	r.m.sleep = func(ctx context.Context, d time.Duration) error {
		if waits = append(waits, d); len(waits) == 8 {
			r.allowCalls()
		}
		if len(waits) == 10 {
			r.refuseCalls(503, "list")
		}
		if len(waits) == 11 {
			cancel()
		}
		return ctx.Err()
	}
	r.m.keep(ctx)
	sec := time.Second
	if want := []time.Duration{sec, 2 * sec, 4 * sec, 8 * sec, 16 * sec, 30 * sec, 30 * sec, 30 * sec, 5 * sec, 5 * sec, sec}; !slices.Equal(waits, want) {
		t.Errorf("waited %v, want %v", waits, want)
	}
}

// The sessions end by the clock whatever becomes of the tidying up, which waits for the API and between two rounds.
func TestSessionsEndWhileThePodsAreTidiedUp(t *testing.T) {
	r := newCluster(t, 1, options{})
	r.open()
	r.later(time.Hour)
	r.m.sleep = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.m.Run(ctx); close(done) }()
	for i := 0; r.sessions.Live() > 0; i++ {
		if i == 100 {
			t.Error("a session of an hour ago is still there")
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

// Who takes a call and never answers is given up, each after its time: the API, a pod, a name server.
func TestWhoDoesNotAnswerIsNotWaitedFor(t *testing.T) {
	const soon, never = 100 * time.Millisecond, time.Hour
	silent := func(r *rig, call string) { r.api.Do(func() { r.api.Silent = call }) }
	distrusted := func(r *rig) {
		for _, p := range r.pods {
			r.m.distrust(p.id)
		}
	}
	for name, do := range map[string]func(r *rig){
		"a list, to tidy up": func(r *rig) {
			r.m.wait.list = soon
			silent(r, "list")
			r.tidy(false)
			r.notReady("no list", "cluster API")
		},
		"a list, for a call": func(r *rig) {
			r.m.wait.list = soon
			silent(r, "list")
			r.refused("browser_open", address, cCapacity)
		},
		"a deletion, to tidy up": func(r *rig) {
			r.m.wait.retire = soon
			distrusted(r)
			silent(r, "delete")
			r.tidy(false)
		},
		"a deletion, after a session": func(r *rig) {
			s := r.open()
			r.m.wait.retire = soon
			silent(r, "delete")
			r.do("browser_close", of(s))
		},
		"all deletions together": func(r *rig) {
			r.m.wait.round = soon
			distrusted(r)
			silent(r, "delete")
			r.tidy(false)
		},
		"who a pod is": func(r *rig) {
			r.m.wait.identity = soon
			over := make(chan struct{})
			t.Cleanup(func() { close(over) })
			r.pods[0].set(wire.PathIdentity, func(http.ResponseWriter, []byte) bool { <-over; return true })
			r.open() // on the other one
		},
		"where the proxy is": func(r *rig) {
			r.m.wait.name = soon
			r.m.resolve = func(ctx context.Context, _, _ string) ([]netip.Addr, error) { <-ctx.Done(); return nil, ctx.Err() }
			r.refused("browser_open", address, cProxy)
		},
	} {
		r := newCluster(t, 3, options{})
		r.m.wait.list, r.m.wait.identity, r.m.wait.retire, r.m.wait.round = never, never, never, never // so that one is not held by another
		done := make(chan struct{})
		go func() { defer close(done); do(r) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: it is still waited for", name)
		}
	}
}

// While this process says that it is ready, a call gets its list: the two have one limit.
func TestAnAPIThatIsTooSlowForACallIsNotReady(t *testing.T) {
	r := newCluster(t, 2, options{})
	r.m.wait.list = 300 * time.Millisecond
	slow := func(d time.Duration) {
		r.api.Do(func() { r.api.Instead = func(http.ResponseWriter, string) bool { time.Sleep(d); return false } })
	}
	slow(400 * time.Millisecond)
	r.tidy(false)
	r.notReady("too slow", "cluster API")
	r.wantMetric("too slow", "cluster_api_up 0")
	r.refused("browser_open", address, cCapacity)
	slow(20 * time.Millisecond)
	r.tidy(true)
	r.isReady("slow")
	r.open()
}

func TestAMistakeWhileTidyingUpDoesNotEndTheProcess(t *testing.T) {
	r := newCluster(t, 1, options{})
	r.m.cfg.Pods.(*Cluster).API = nil
	n := 0
	r.m.sleep = func(context.Context, time.Duration) error {
		if n++; n == 2 {
			return context.Canceled
		}
		return nil
	}
	r.m.keep(t.Context())
	r.wantMetric("a panic", "panics_total 2")
	r.notReady("a panic", "cluster API")
}

// The pods on Kubernetes ask no name server: they are told where the proxy is, not what it is called.
func TestAPodIsToldTheAddressOfTheProxy(t *testing.T) {
	r := newCluster(t, 4, options{})
	asked := []string{}
	var ips []netip.Addr
	var err error
	r.m.resolve = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		asked = append(asked, network+" "+host)
		return ips, err
	}
	err = errors.New("no such host")
	r.refused("browser_open", address, cProxy)
	r.expect("a name that nobody knows") // nothing was registered, and no pod was told anything
	ips, err = nil, nil
	r.refused("browser_open", address, cProxy)
	r.wantDeleted("a pod that heard of nothing")

	ips = []netip.Addr{netip.MustParseAddr("fd00::12"), netip.MustParseAddr("::ffff:10.96.7.7")}
	asked = nil
	r.do("browser_close", of(r.open()))
	if got := r.pods[0].claim.Proxy; got != "10.96.7.7:3128" || !slices.Equal(asked, []string{"ip proxy.test"}) {
		t.Errorf("told %q, asked %q", got, asked)
	}
	ips = ips[:1]
	r.do("browser_close", of(r.open()))
	if got := r.pods[1].claim.Proxy; got != "[fd00::12]:3128" || len(asked) != 2 {
		t.Errorf("told %q, asked %q", got, asked)
	}
	r.m.cfg.Proxy = "10.96.7.8:3128"
	r.do("browser_close", of(r.open()))
	if got := r.pods[2].claim.Proxy; got != "10.96.7.8:3128" || len(asked) != 2 {
		t.Errorf("told %q, asked %q", got, asked)
	}

	// in compose the pods know the name, which may lead elsewhere for them than for the manager
	c := newRig(t, options{})
	c.m.resolve = r.m.resolve
	c.open()
	if got := c.pods[0].claim.Proxy; got != "proxy.test:3128" || len(asked) != 2 {
		t.Errorf("a static list: told %q, asked %q", got, asked)
	}
}

// --- a session whose pod is gone (ADR-0001 D39)

func TestASessionWhosePodIsGoneEndsAndGivesItsPlaceBack(t *testing.T) {
	for name, c := range map[string]struct {
		lose  func(r *rig)
		later []string // what is still to be deleted afterwards
	}{
		"it is not there":      {func(r *rig) { r.gone("session-1") }, nil},
		"it is on its way out": {func(r *rig) { r.change("session-1", func(p *kubetest.Pod) { p.Terminating = true }) }, nil},
		"it was evicted":       {func(r *rig) { r.change("session-1", func(p *kubetest.Pod) { p.Phase, p.NotReady = "Failed", true }) }, []string{"session-1 uid-0001"}},
	} {
		r := newCluster(t, 1, options{tenants: "tenants: {acme: {enabled: true, concurrentSessions: 1}}"})
		s := r.open()
		r.add("session-2", "uid-0002")
		r.tidy(true)
		r.m.reap()
		r.live(1)
		r.refusedFor("acme", "bob", "browser_open", address, cCapacity)
		c.lose(r)
		r.did()
		r.tidy(true)
		r.m.reap()
		r.expect(name, "finish") // and there is nobody who could be told to close
		r.live(0)
		r.wantDeleted(name)
		r.wantMetric(name, `ended_total{why="pod_gone"} 1`)
		if !strings.Contains(r.log.String(), `"why":"pod_gone"`) {
			t.Errorf("%s: the log does not say so", name)
		}
		r.refused("browser_snapshot", of(s), cEnded)
		r.openFor("acme", "bob")
		r.tidy(true)
		r.wantDeleted(name+", later", c.later...)
	}
}

func TestACallUnderWayIsFinishedWhenThePodIsGone(t *testing.T) {
	r := newCluster(t, 1, options{})
	s := r.open()
	r.pods[0].set(wire.PathSnapshot, func(http.ResponseWriter, []byte) bool {
		r.change("session-1", func(p *kubetest.Pod) { p.Terminating = true })
		r.tidy(true)
		r.m.reap()
		r.live(1)
		return false
	})
	r.do("browser_snapshot", of(s))
	r.did()
	r.refused("browser_snapshot", of(s), cEnded)
	r.expect("the next call", "finish")
	r.live(0)
}

// A list says what was so when it was asked for. A pod that has been made since, and has got a session, is not in it.
func TestAListOfBeforeTheSessionDoesNotEndIt(t *testing.T) {
	r := newCluster(t, 0, options{})
	s := ""
	r.api.Do(func() {
		r.api.Late = func(string) {
			r.api.Do(func() { r.api.Late = nil })
			r.add("session-1", "uid-0001")
			s = r.open()
		}
	})
	r.tidy(true)
	r.m.reap()
	r.live(1)
	r.tidy(true)
	r.m.reap()
	r.live(1)
	r.do("browser_snapshot", of(s))
}

func TestOnlyACompleteListEndsASession(t *testing.T) {
	r := newCluster(t, 2, options{})
	s := r.open()
	r.gone("session-1")
	r.refuseCalls(503, "list")
	r.tidy(false)
	r.m.reap()
	r.live(1)
	r.allowCalls()
	r.add("session-3", "uid-0003")
	r.api.Do(func() { r.api.Page = 1 })
	r.tidy(true)
	r.m.reap()
	r.live(1)
	r.api.Do(func() { r.api.Page = 0 })
	r.tidy(true)
	r.refused("browser_snapshot", of(s), cEnded)
	r.live(0)
}

// The address of a pod that is gone is given to the next one, which may go to another member, all before any list has told of it.
func TestAnAddressBelongsToOneSession(t *testing.T) {
	r := newCluster(t, 1, options{})
	s := r.open()
	r.addAt("session-2", "uid-0002", r.gone("session-1"))
	r.did()
	other := r.openFor("other", "bob")
	r.m.beside.Wait()
	if did := r.did(); !slices.Contains(did, "finish") || !slices.Contains(did, "session-2 claim") || slices.Contains(did, "session-2 close") {
		t.Errorf("the address changes hands: %v", did)
	}
	r.live(1)
	r.wantMetric("the address changes hands", `ended_total{why="pod_gone"} 1`)
	r.refused("browser_snapshot", of(s), cEnded)
	r.refused("browser_navigate", of(s, "url", alpha+"private?q=1"), cCapacity) // it is gone, and there is no pod for a new one
	r.expect("nothing of the first is sent there")
	if a := r.call("other", "bob", "browser_snapshot", of(other)); a.IsError {
		t.Errorf("the other: %s", a.Raw)
	}

	// what a call under way still sends would go there too: the pod is not taken before that is over
	r = newCluster(t, 1, options{})
	s = r.open()
	r.pods[0].set(wire.PathSnapshot, func(http.ResponseWriter, []byte) bool {
		r.addAt("session-2", "uid-0002", r.gone("session-1"))
		r.refusedFor("other", "bob", "browser_open", address, cCapacity)
		return false
	})
	r.do("browser_snapshot", of(s))
	r.openFor("other", "bob")
	r.m.beside.Wait()
	r.live(1)

	// the member who comes back, whose earlier session would have to go anyway: it ends once
	r = newCluster(t, 1, options{})
	r.open()
	r.addAt("session-2", "uid-0002", r.gone("session-1"))
	r.later(3 * time.Minute)
	r.did()
	r.open()
	r.m.beside.Wait()
	if did := r.did(); len(slices.DeleteFunc(did, func(e string) bool { return e != "finish" })) != 1 {
		t.Errorf("the same member: %v", did)
	}
	r.wantMetric("the same member", `ended_total{why="pod_gone"} 1`)
	r.live(1)

	// in compose: the container has ended without a word and was started again
	r = newRig(t, options{pods: 1})
	s = r.open()
	r.pods[0].mu.Lock()
	r.pods[0].start()
	r.pods[0].mu.Unlock()
	r.openFor("other", "bob")
	r.m.beside.Wait()
	r.live(1)
	r.did()
	r.refused("browser_snapshot", of(s), cEnded)
	r.expect("nothing of the first is sent there")
}

// The API says who a pod is. One that says something else in the middle of a session is taken away, and the session before it: its
// registration at the proxy would be good for the rest of its hour.
func TestASessionWhosePodSaysItIsAnotherEndsBeforeThePodIsDeleted(t *testing.T) {
	r := newCluster(t, 2, options{})
	s := r.open()
	r.pods[0].mu.Lock()
	r.pods[0].id = "uid-of-another"
	r.pods[0].mu.Unlock()
	r.openFor("other", "bob") // all of them are asked who they are
	r.did()
	r.api.Did()
	r.tidy(true)
	r.wantDeleted("the session has it still")
	r.m.reap()
	r.expect("the end of the session", "finish", "session-1 close")
	r.live(1)
	r.tidy(true)
	r.wantDeleted("then the pod, once", "session-1 uid-0001")
	r.wantMetric("both", `pods_deleted_total{reason="stranger"} 1`, `ended_total{why="stranger"} 1`)
	if strings.Contains(r.metrics(), `pods_deleted_total{reason="used"} 1`) {
		t.Error("it is counted as used")
	}
	r.refused("browser_snapshot", of(s), cEnded)

	// when the API does not delete it at once
	r = newCluster(t, 2, options{})
	s = r.open()
	r.pods[0].mu.Lock()
	r.pods[0].id = "uid-of-another"
	r.pods[0].mu.Unlock()
	r.m.pods(t.Context())
	r.refuseCalls(500, "delete")
	r.refused("browser_snapshot", of(s), cEnded)
	r.live(0)
	r.allowCalls()
	r.api.Did()
	r.tidy(true)
	r.wantDeleted("later", "session-1 uid-0001")
	r.wantMetric("later", `pods_deleted_total{reason="stranger"} 1`)
}

// What is stopping claims no other pod: it could not end that session in time.
func TestNoSecondPodIsClaimedWhenTheProcessStops(t *testing.T) {
	r := newCluster(t, 2, options{})
	r.pods[0].set(wire.PathClaim, func(w http.ResponseWriter, b []byte) bool {
		r.m.mu.Lock()
		r.m.closing = true
		r.m.mu.Unlock()
		return refuses(wire.ClaimFailed)(w, b)
	})
	r.refused("browser_open", address, cCapacity)
	r.expect("one claim", "register", "session-1 claim", "finish", "session-1 close")
}
