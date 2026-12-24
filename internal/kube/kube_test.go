package kube

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"idp-browser/internal/kube/kubetest"
)

func client(t *testing.T, a *kubetest.API) *Client {
	t.Helper()
	c, err := New(a.Host(), a.Port(), a.Dir, kubetest.Namespace, kubetest.Selector)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func failure(t *testing.T, name string, err error) *Failure {
	t.Helper()
	var f *Failure
	if !errors.As(err, &f) {
		t.Fatalf("%s: %v is no failure of the API", name, err)
	}
	return f
}

func TestTheListIsWhatTheAPISaysOfEachPod(t *testing.T) {
	a := kubetest.New(t,
		kubetest.Pod{Name: "ready", UID: "uid-0001", IP: "10.1.0.1"},
		kubetest.Pod{Name: "starting", UID: "uid-0002", IP: "10.1.0.2", NotReady: true},
		kubetest.Pod{Name: "pending", UID: "uid-0003", Phase: "Pending", NotReady: true},
		kubetest.Pod{Name: "going", UID: "uid-0004", IP: "10.1.0.4", Terminating: true},
		kubetest.Pod{Name: "failed", UID: "uid-0005", IP: "10.1.0.5", Phase: "Failed", NotReady: true},
		kubetest.Pod{Name: "six", UID: "uid-0006", IP: "fd00::6"},
		kubetest.Pod{Name: "another-one", UID: "uid-0007", IP: "10.1.0.7", Component: "renderer"},
		kubetest.Pod{Name: "elsewhere", UID: "uid-0008", IP: "10.1.0.8", Namespace: "idp-browser"},
	)
	pods, more, err := client(t, a).List(ctx(t))
	if err != nil || more {
		t.Fatal(err, more)
	}
	var got []string
	for _, p := range pods {
		got = append(got, fmt.Sprintf("%s %s %s running=%v ready=%v going=%v", p.Name, p.UID, p.IP, p.Running, p.Ready, p.Going))
	}
	want := []string{
		"ready uid-0001 10.1.0.1 running=true ready=true going=false",
		"starting uid-0002 10.1.0.2 running=true ready=false going=false",
		"pending uid-0003 invalid IP running=false ready=false going=false",
		"going uid-0004 10.1.0.4 running=true ready=true going=true",
		"failed uid-0005 10.1.0.5 running=false ready=false going=false",
		"six uid-0006 fd00::6 running=true ready=true going=false",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	a.Check()

	a.Do(func() { a.Page = 2 })
	if pods, more, err := client(t, a).List(ctx(t)); err != nil || !more || len(pods) != 2 {
		t.Errorf("of more pods than one answer holds: %d %v %v", len(pods), more, err)
	}
	a.Do(func() { a.Page, a.Pods = 0, nil })
	if pods, more, err := client(t, a).List(ctx(t)); err != nil || more || len(pods) != 0 {
		t.Errorf("of no pods: %v %v %v", pods, more, err)
	}
	a.Check()
}

// The token is good for an hour, and the kubelet puts a new one into the file; so it does with the authority of the API.
func TestTheServiceAccountIsReadAgainWhenItChanges(t *testing.T) {
	a := kubetest.New(t, kubetest.Pod{Name: "ready", UID: "uid-0001", IP: "10.1.0.1"})
	c := client(t, a)
	list := func(name string) error {
		t.Helper()
		pods, _, err := c.List(ctx(t))
		if err == nil && len(pods) != 1 {
			t.Errorf("%s: %v", name, pods)
		}
		return err
	}
	if err := list("the first token"); err != nil {
		t.Fatal(err)
	}
	a.Rotate("token-2")
	if err := list("the second token"); err != nil {
		t.Errorf("after the token was rotated: %v", err)
	}
	a.NewCA()
	a.Rotate("token-3")
	if err := list("another authority"); err != nil {
		t.Errorf("after the authority was rotated: %v", err)
	}
	a.Forget("token-4")
	if f := failure(t, "an old token", list("an old token")); f.Status != http.StatusUnauthorized || f.Reason != "Unauthorized" || f.Call != "list" {
		t.Errorf("%+v", f)
	}
	if err := os.Remove(filepath.Join(a.Dir, "token")); err != nil {
		t.Fatal(err)
	}
	a.Did()
	failure(t, "no token", list("no token"))
	if did := a.Did(); len(did) != 0 {
		t.Errorf("asked without a token: %v", did)
	}
}

func TestOnlyTheServerOfTheClusterIsBelieved(t *testing.T) {
	a, b := kubetest.New(t), kubetest.New(t, kubetest.Pod{Name: "ready", UID: "uid-0001", IP: "10.1.0.1"})
	c, err := New(b.Host(), b.Port(), a.Dir, kubetest.Namespace, kubetest.Selector) // what a trusts, and the address of b
	if err != nil {
		t.Fatal(err)
	}
	if pods, _, err := c.List(ctx(t)); err == nil {
		t.Errorf("a server with a certificate of somebody else was believed: %v", pods)
	}
	if did := b.Did(); len(did) != 0 {
		t.Errorf("and it was given the token: %v", did)
	}
	if tr := client(t, a).http.Transport.(*http.Transport); tr.Proxy != nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 || tr.MaxResponseHeaderBytes == 0 {
		t.Errorf("a proxy of the environment would get the token, or headers are read without end: %+v", tr) // net/http uses none for loopback, so it cannot be seen here
	}
	// no redirect is followed: the token would go with it
	a.Do(func() {
		a.Instead = func(w http.ResponseWriter, _ string) bool {
			w.Header().Set("Location", "https://"+a.Host()+":"+a.Port()+"/api/v1/secrets")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return true
		}
	})
	if f := failure(t, "a redirect", func() error { _, _, err := client(t, a).List(ctx(t)); return err }()); f.Status != http.StatusTemporaryRedirect {
		t.Errorf("%+v", f)
	}
	a.Check()
}

const (
	open  = `{"kind":"PodList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[`
	good  = `{"metadata":{"name":"ready","namespace":"idp-browser-sessions","uid":"uid-0001"},"status":{"phase":"Running","podIP":"10.1.0.1","conditions":[{"type":"Ready","status":"True"}]}}`
	other = `{"metadata":{"name":"other","namespace":"idp-browser-sessions","uid":"uid-0002"},"status":{"phase":"Running","podIP":"10.1.0.2"}}`
)

func TestAnAnswerThatIsNotAListOfPodsIsNone(t *testing.T) {
	a := kubetest.New(t)
	c := client(t, a)
	say := func(status int, raw string) {
		a.Do(func() {
			a.Instead = func(w http.ResponseWriter, _ string) bool {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(raw))
				return true
			}
		})
	}
	say(200, open+good+","+other+"]}")
	if pods, _, err := c.List(ctx(t)); err != nil || len(pods) != 2 {
		t.Fatalf("what the others are made of is not taken: %v %v", pods, err)
	}
	with := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("no %s", old)
		}
		return open + other + "," + strings.Replace(good, old, new, 1) + "]}"
	}
	for name, raw := range map[string]string{
		"nothing":                 "",
		"no JSON":                 "<html>",
		"half of it":              open + good,
		"two of them":             open + good + "]}" + open + "]}",
		"no kind":                 `{"items":[]}`,
		"another kind":            `{"kind":"SecretList","apiVersion":"v1","metadata":{},"items":[]}`,
		"no items":                `{"kind":"PodList","apiVersion":"v1","metadata":{}}`,
		"items of null":           `{"kind":"PodList","apiVersion":"v1","metadata":{},"items":null}`,
		"items that are no list":  `{"kind":"PodList","apiVersion":"v1","metadata":{},"items":{}}`,
		"a status":                `{"kind":"Status","apiVersion":"v1","status":"Failure"}`,
		"a pod without a name":    with(`"name":"ready",`, ""),
		"a name with a path":      with(`"ready"`, `"../../secrets/x"`),
		"a name with a slash":     with(`"ready"`, `"a/b"`),
		"a name of dots":          with(`"ready"`, `".."`),
		"a name in capitals":      with(`"ready"`, `"Ready"`),
		"a name that is too long": with(`"ready"`, `"`+strings.Repeat("a", 254)+`"`),
		"a pod without a UID":     with(`,"uid":"uid-0001"`, ""),
		"a UID with a line break": with(`uid-0001`, `uid-0001\n`),
		"a UID that is too long":  with(`uid-0001`, strings.Repeat("a", 200)),
		"one identity twice":      with(`uid-0001`, `uid-0002`),
		"one name twice":          with(`"ready"`, `"other"`),
		"another namespace":       with(`"idp-browser-sessions"`, `"idp-browser"`),
		"no namespace":            with(`"namespace":"idp-browser-sessions",`, ""),
		"an address that is none": with(`10.1.0.1`, `proxy.test`),
		"an address with a port":  with(`10.1.0.1`, `10.1.0.1:80`),
		"loopback":                with(`10.1.0.1`, `127.0.0.1`),
		"loopback in IPv6":        with(`10.1.0.1`, `::ffff:127.0.0.1`),
		"every address":           with(`10.1.0.1`, `0.0.0.0`),
		"the metadata service":    with(`10.1.0.1`, `169.254.169.254`),
		"a zone":                  with(`10.1.0.1`, `fd00::1%eth0`),
		"a deletion that is odd":  with(`"uid":`, `"deletionTimestamp":{},"uid":`),
		"a huge answer":           open + good + `],"x":"` + strings.Repeat("a", 9<<20) + `"}`,
	} {
		say(200, raw)
		pods, _, err := c.List(ctx(t))
		if err == nil {
			t.Errorf("%s: taken: %v", name, pods)
			continue
		}
		if len(pods) != 0 {
			t.Errorf("%s: pods and an error: %v", name, pods)
		}
		if f := failure(t, name, err); f.Call != "list" || len(f.Error()) > 300 || strings.ContainsAny(f.Error(), "\n") {
			t.Errorf("%s: %q", name, f)
		}
	}
	say(500, open+good+"]}")
	if _, _, err := c.List(ctx(t)); failure(t, "500", err).Status != 500 {
		t.Error("the list of a server in disorder was taken")
	}
	say(403, `{"kind":"Status","reason":"Forbidden`+strings.Repeat("\\nx", 200)+`"}`)
	if _, _, err := c.List(ctx(t)); failure(t, "403", err).Reason != "" || failure(t, "403", err).Status != 403 {
		t.Errorf("a reason that is none is repeated: %v", err)
	}
	slow := make(chan struct{})
	defer close(slow)
	a.Do(func() {
		a.Instead = func(w http.ResponseWriter, _ string) bool {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-slow
			return true
		}
	})
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := c.List(short); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("an answer that does not come: %v after %s", err, time.Since(start))
	}
}

func TestAPodIsDeletedAtOnceAndOnlyIfItIsThisOne(t *testing.T) {
	a := kubetest.New(t,
		kubetest.Pod{Name: "used", UID: "uid-0001", IP: "10.1.0.1"},
		kubetest.Pod{Name: "again", UID: "uid-0002", IP: "10.1.0.2"},
		kubetest.Pod{Name: "stays", UID: "uid-0003", IP: "10.1.0.3", Finalizer: true},
	)
	c := client(t, a)
	did := func(name string, want ...string) {
		t.Helper()
		if got := a.Did(); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if err := c.Remove(ctx(t), "used", "uid-0001"); err != nil {
		t.Errorf("a pod: %v", err)
	}
	did("a pod", "delete used uid-0001", "get used")
	if err := c.Remove(ctx(t), "used", "uid-0001"); err != nil {
		t.Errorf("a pod that is gone: %v", err)
	}
	did("a pod that is gone", "delete used uid-0001")
	if err := c.Remove(ctx(t), "again", "uid-of-before"); err != nil {
		t.Errorf("the pod that had the name before: %v", err)
	}
	did("the pod that had the name before", "delete again uid-of-before", "get again")
	if err := c.Remove(ctx(t), "stays", "uid-0003"); err != nil {
		t.Errorf("a pod that is on its way out: %v", err)
	}
	if names := a.Names(); !slices.Equal(names, []string{"again", "stays"}) {
		t.Errorf("left: %v", names)
	}
	a.Check()

	// what is not so is not said to be so
	a.Do(func() {
		a.Instead = func(w http.ResponseWriter, call string) bool { // it says yes and does nothing
			if strings.HasPrefix(call, "delete") {
				w.WriteHeader(200)
				return true
			}
			return false
		}
	})
	if f := failure(t, "a deletion that did not happen", c.Remove(ctx(t), "again", "uid-0002")); f.Call != "delete" {
		t.Errorf("%+v", f)
	}
	for _, status := range []int{403, 401, 429, 500, 503, 302} {
		a.Do(func() {
			a.Instead = func(w http.ResponseWriter, call string) bool {
				if strings.HasPrefix(call, "delete") {
					kubetest.Refuse(w, status, "Forbidden")
					return true
				}
				return false
			}
		})
		if f := failure(t, "a refusal", c.Remove(ctx(t), "again", "uid-0002")); f.Status != status || f.Call != "delete" {
			t.Errorf("%d: %+v", status, f)
		}
	}
	// deleted, but whether it is gone cannot be learnt
	a.Do(func() {
		a.Instead = func(w http.ResponseWriter, call string) bool {
			if strings.HasPrefix(call, "get") {
				kubetest.Refuse(w, 500, "InternalError")
				return true
			}
			return false
		}
	})
	if f := failure(t, "no word about it", c.Remove(ctx(t), "again", "uid-0002")); f.Call != "get" {
		t.Errorf("%+v", f)
	}
	a.Did()
	for _, bad := range [][2]string{{"", "uid-0002"}, {"again", ""}, {"../x", "uid-0002"}, {"a/b", "uid-0002"}, {"again?dryRun=All", "uid-0002"}} {
		if c.Remove(ctx(t), bad[0], bad[1]) == nil {
			t.Errorf("%q was deleted", bad)
		}
	}
	did("names that are none")
	a.Stop()
	if f := failure(t, "nobody there", c.Remove(ctx(t), "again", "uid-0002")); f.Status != 0 || f.Err == nil {
		t.Errorf("%+v", f)
	}
}

func TestTheClientNeedsAClusterAndAnExactSelector(t *testing.T) {
	a := kubetest.New(t)
	ok := func(host, port, dir, ns, selector string) bool {
		_, err := New(host, port, dir, ns, selector)
		return err == nil
	}
	if !ok(a.Host(), a.Port(), a.Dir, "ns", "a=b") || !ok("fd00::1", "443", a.Dir, "ns", "app.kubernetes.io/component=session,x=y") {
		t.Error("what is in order is refused")
	}
	empty := t.TempDir()
	noCA := t.TempDir()
	_ = os.WriteFile(filepath.Join(noCA, "token"), []byte("t"), 0o600)
	_ = os.WriteFile(filepath.Join(noCA, "ca.crt"), []byte("no certificate"), 0o600)
	twoLines := t.TempDir()
	ca, _ := os.ReadFile(filepath.Join(a.Dir, "ca.crt"))
	_ = os.WriteFile(filepath.Join(twoLines, "ca.crt"), ca, 0o600)
	_ = os.WriteFile(filepath.Join(twoLines, "token"), []byte("a\nX-Other: b"), 0o600)
	for name, c := range map[string][5]string{
		"no host":                    {"", "443", a.Dir, "ns", "a=b"},
		"no port":                    {"10.96.0.1", "", a.Dir, "ns", "a=b"},
		"no service account":         {"10.96.0.1", "443", empty, "ns", "a=b"},
		"an authority that is none":  {"10.96.0.1", "443", noCA, "ns", "a=b"},
		"a token of two lines":       {"10.96.0.1", "443", twoLines, "ns", "a=b"},
		"no namespace":               {"10.96.0.1", "443", a.Dir, "", "a=b"},
		"a namespace that is a path": {"10.96.0.1", "443", a.Dir, "ns/../x", "a=b"},
		"no selector: every pod":     {"10.96.0.1", "443", a.Dir, "ns", ""},
		"a selector of exceptions":   {"10.96.0.1", "443", a.Dir, "ns", "a!=b"},
		"a selector of a name":       {"10.96.0.1", "443", a.Dir, "ns", "a"},
		"a selector with a gap":      {"10.96.0.1", "443", a.Dir, "ns", "a=b,"},
	} {
		if ok(c[0], c[1], c[2], c[3], c[4]) {
			t.Errorf("%s: taken", name)
		}
	}
}
