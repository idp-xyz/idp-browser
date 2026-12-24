package manager

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	wire "idp-browser/internal/sessionwire"
)

// Pod is a session pod.
type Pod struct {
	// ID is its identity, what the messages to it are bound to and what the manager remembers it by. It is the word of the list, which
	// has it from who made the pod: on Kubernetes metadata.uid, as the API gives it. It is not the word of the pod: the manager asks the
	// pod too (Identify) and does not use one that says something else. An address is no identity: it is used again.
	ID   string
	Addr string // host:port of its messages
	Name string // on Kubernetes: what the API calls it, for as long as it is there
	// State is what the pod says it is in: wire.Fresh, wire.Claimed or wire.Ended; or one of the three below. The manager fills it in.
	State string
}

const (
	Silent   = "silent"   // it does not say: it is starting, stuck, or gone
	Stranger = "stranger" // it says that it is another than the list says
	Twice    = "twice"    // its identity is in the list twice
)

// podGone is why a session ends whose pod is not there any more, or is on its way out.
const podGone = "pod_gone"

// Pods is where the session pods come from and where they go. The manager decides which one it takes, and takes none twice,
// whatever the pod says about itself: an implementation only lists and removes, in the time that ctx gives it.
type Pods interface {
	// List is every pod there is now, with its ID and Addr. A pod that is on its way out is not in it: the number of the pods is also
	// what the share of a tenant is made of.
	List(ctx context.Context) ([]Pod, error)
	// Retire takes a pod away that is not to be used again: the manager calls it once for every pod it has sent a claim to, whatever
	// became of that, after the session is over and the pod was told to close. One that said that somebody else has claimed it is not
	// told to close, and is taken away too. When it fails, the pod is not used again all the same. On Kubernetes, where a new pod is made
	// for one that is deleted, the manager also looks for the ones that never become ready, and tries again what failed (cluster.go).
	Retire(ctx context.Context, p Pod) error
}

// Static is the list of a setting, for compose: the containers are there, and one whose session has ended exits and is started
// again by the runtime. So there is nothing to take away; the next process at the address has another identity.
//
// There is nobody to ask for that identity but the pod itself. A pod that was taken over need not exit, and can come back under a
// new name for the next session of anybody: with this list a pod is not contained to one session. It is for one trusted person
// (platform design, section 2).
type Static struct {
	// Addrs are host:port. A name that resolves to several addresses is as many pods (the replicas of a compose service).
	Addrs []string
}

func (s *Static) Retire(context.Context, Pod) error { return nil }

func (s *Static) List(ctx context.Context) ([]Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, identityTime)
	defer cancel()
	found := make([][]Pod, len(s.Addrs))
	together(len(s.Addrs), func(i int) {
		host, port, _ := net.SplitHostPort(s.Addrs[i])
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil { // no container has the name just now
			found[i] = []Pod{{Addr: s.Addrs[i], State: Silent}}
			return
		}
		found[i] = make([]Pod, len(ips))
		together(len(ips), func(j int) {
			found[i][j] = Identify(ctx, net.JoinHostPort(ips[j].Unmap().String(), port))
		})
	})
	return slices.Concat(found...), nil
}

// identityTime is how long the pods have to say who they are, twice: for a static list, and for the manager.
const identityTime = 1500 * time.Millisecond

// together runs f for 0 to n-1 side by side and waits for all. A panic in one becomes a panic of the caller, who guards against
// it: in a goroutine of its own it would end the process.
func together(n int, f func(i int)) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var caught *relayed
	for i := range n {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					defer mu.Unlock()
					caught = &relayed{r, debug.Stack()}
				}
			}()
			f(i)
		})
	}
	wg.Wait()
	if caught != nil {
		panic(caught)
	}
}

// relayed is a panic of another goroutine, with where it was.
type relayed struct {
	value any
	stack []byte
}

var podIDShape = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`)

// Identify asks the pod at addr who it is and what state it is in.
func Identify(ctx context.Context, addr string) Pod {
	p := Pod{Addr: addr, State: Silent}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+wire.PathIdentity, nil)
	if err != nil {
		return p
	}
	status, raw, err := exchange(req, 4<<10)
	var id wire.Identity
	if err != nil || status != http.StatusOK || wire.DecodeStrict(raw, &id) != nil || !podIDShape.MatchString(id.Pod) {
		return p
	}
	switch id.State {
	case wire.Fresh, wire.Claimed, wire.Ended:
		p.ID, p.State = id.Pod, id.State
	}
	return p
}
