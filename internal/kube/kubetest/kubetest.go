// Package kubetest is a Kubernetes API for tests: the pods of a few namespaces, behind TLS and a bearer token. It lets through what the
// Role of the session manager lets through (deploy/kubernetes/sessions.yaml), and writes down everything else as a mistake.
package kubetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	Namespace = "idp-browser-sessions"
	Selector  = "app.kubernetes.io/component=session"
)

// Pod is a pod of the fake API. The zero values are a pod that runs and is ready.
type Pod struct {
	Name, UID, IP, Namespace string
	Phase                    string // "": Running
	NotReady, Terminating    bool
	Component                string // "": session
	Finalizer                bool   // it stays, terminating, when it is deleted
}

// API is the server. Its fields are guarded by Do.
type API struct {
	t      *testing.T
	server *httptest.Server
	Dir    string // the service account: token, ca.crt
	over   chan struct{}

	mu       sync.Mutex
	token    string
	Pods     []Pod
	Calls    []string                                      // "list", "get NAME", "delete NAME UID", in order
	Refused  []string                                      // what the Role does not allow, and what was asked wrongly
	Instead  func(w http.ResponseWriter, call string) bool // answers a call in place of the API; true: it has
	Silent   string                                        // a call that begins so is never answered
	Late     func(call string)                             // runs before a pod is deleted, and when the answer to a list is made up and not sent yet
	Page     int                                           // at most this many pods in one answer (0: the limit that was asked for)
	Created  int
	Replicas bool // a pod that was deleted is replaced by a new one, as a Deployment does
}

// New starts an API with these pods.
func New(t *testing.T, pods ...Pod) *API {
	t.Helper()
	a := &API{t: t, Dir: t.TempDir(), Pods: pods, over: make(chan struct{})}
	a.start()
	a.Rotate("token-1")
	t.Cleanup(func() { close(a.over); a.server.Close() })
	return a
}

// start starts the server with a certificate of a new authority, and writes that into the service account.
func (a *API) start() {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "a cluster"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
	if err != nil {
		a.t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(a)
	if a.server != nil { // at the same address
		addr := a.server.Listener.Addr().String()
		a.server.Close()
		s.Listener.Close()
		if s.Listener, err = net.Listen("tcp", addr); err != nil {
			a.t.Fatal(err)
		}
	}
	s.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	s.Config.ErrorLog = nil
	s.StartTLS()
	a.server = s
	a.write("ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
}

func (a *API) write(name, content string) {
	if err := os.WriteFile(filepath.Join(a.Dir, name), []byte(content), 0o600); err != nil {
		a.t.Fatal(err)
	}
}

// Host and Port are what KUBERNETES_SERVICE_HOST and _PORT say in a pod.
func (a *API) Host() string {
	h, _, _ := net.SplitHostPort(a.server.Listener.Addr().String())
	return h
}
func (a *API) Port() string {
	_, p, _ := net.SplitHostPort(a.server.Listener.Addr().String())
	return p
}

// Rotate makes the API take only this token, and puts it into the service account as the kubelet does.
func (a *API) Rotate(token string) {
	a.Do(func() { a.token = token })
	a.write("token", token+"\n")
}

// Forget makes the API take only this token, and does not tell the service account.
func (a *API) Forget(token string) { a.Do(func() { a.token = token }) }

// NewCA restarts the API at the same address with the certificate of another authority, which the service account has from then on.
func (a *API) NewCA() { a.start() }

// Stop makes the API unreachable.
func (a *API) Stop() { a.server.Close() }

// Do runs f while nobody else looks at the fields.
func (a *API) Do(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

// Did is what was asked since the last time.
func (a *API) Did() (calls []string) {
	a.Do(func() { calls, a.Calls = a.Calls, nil })
	return calls
}

// Names are the pods there are.
func (a *API) Names() (names []string) {
	a.Do(func() {
		for _, p := range a.Pods {
			names = append(names, p.Name)
		}
	})
	return names
}

// Check fails the test when something was asked that the Role does not allow, or in a way that the API would not take.
func (a *API) Check() {
	a.t.Helper()
	a.Do(func() {
		for _, r := range a.Refused {
			a.t.Errorf("asked of the API: %s", r)
		}
	})
}

type object = map[string]any

func (p Pod) object() object {
	or := func(v, def string) string {
		if v == "" {
			return def
		}
		return v
	}
	meta := object{"name": p.Name, "namespace": or(p.Namespace, Namespace), "uid": p.UID, "resourceVersion": "7", "labels": object{"app.kubernetes.io/component": or(p.Component, "session")},
		"managedFields": []object{{"manager": "kube-controller-manager", "fieldsV1": object{"f:metadata": object{}}}}}
	if p.Terminating {
		meta["deletionTimestamp"] = "2026-12-24T10:00:00Z"
		meta["deletionGracePeriodSeconds"] = 30
	}
	ready := "True"
	if p.NotReady {
		ready = "False"
	}
	status := object{"phase": or(p.Phase, "Running"), "conditions": []object{{"type": "PodScheduled", "status": "True"}, {"type": "Ready", "status": ready}}, "qosClass": "Burstable"}
	if p.IP != "" {
		status["podIP"], status["podIPs"] = p.IP, []object{{"ip": p.IP}}
	}
	return object{"metadata": meta, "spec": object{"nodeName": "node"}, "status": status}
}

func (p Pod) matches(ns string) bool {
	return (p.Namespace == "" || p.Namespace == ns) && (p.Component == "" || p.Component == "session")
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Refuse answers as the API does when it says no.
func Refuse(w http.ResponseWriter, status int, reason string) {
	answer(w, status, object{"kind": "Status", "apiVersion": "v1", "metadata": object{}, "status": "Failure", "message": "pods is " + reason, "reason": reason, "code": status})
}

// late runs Late while other calls are answered. mu held, before and after.
func (a *API) late(call string) {
	if f := a.Late; f != nil {
		a.mu.Unlock()
		defer a.mu.Lock()
		f(call)
	}
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	wrong := func(format string, args ...any) { a.Refused = append(a.Refused, fmt.Sprintf(format, args...)) }
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	path := "/api/v1/namespaces/" + Namespace + "/pods"
	name, one := strings.CutPrefix(r.URL.Path, path+"/")
	call := ""
	switch {
	case r.Method == http.MethodGet && r.URL.Path == path && r.URL.Query().Get("watch") == "":
		call = "list"
	case r.Method == http.MethodGet && one && !strings.Contains(name, "/"):
		call = "get " + name
	case r.Method == http.MethodDelete && one && !strings.Contains(name, "/"):
		call = "delete " + name
	default: // the Role has no such verb, resource or namespace
		wrong("%s %s", r.Method, r.URL)
		Refuse(w, http.StatusForbidden, "Forbidden")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+a.token {
		a.Calls = append(a.Calls, "unauthorized")
		Refuse(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var options struct {
		APIVersion    string `json:"apiVersion"`
		Kind          string `json:"kind"`
		Grace         *int64 `json:"gracePeriodSeconds"`
		Preconditions struct {
			UID string `json:"uid"`
		} `json:"preconditions"`
	}
	if r.Method == http.MethodDelete {
		if err := json.Unmarshal(body, &options); err != nil || options.Kind != "DeleteOptions" || options.APIVersion != "v1" || options.Grace == nil || *options.Grace != 0 || options.Preconditions.UID == "" {
			wrong("DELETE %s with %s", r.URL, body)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			wrong("DELETE %s of type %q", r.URL, r.Header.Get("Content-Type"))
		}
		call += " " + options.Preconditions.UID
	}
	a.Calls = append(a.Calls, call)
	if a.Silent != "" && strings.HasPrefix(call, a.Silent) {
		a.mu.Unlock()
		select {
		case <-r.Context().Done(): // the caller has given up
		case <-a.over:
		}
		a.mu.Lock()
		return
	}
	if a.Instead != nil && a.Instead(w, call) {
		return
	}
	if call == "list" {
		q := r.URL.Query()
		if q.Get("labelSelector") != Selector || q.Get("resourceVersion") != "" { // without a version: what is so now, not what a cache remembers
			wrong("GET %s", r.URL)
		}
		limit := 0
		if _, err := fmt.Sscan(q.Get("limit"), &limit); err != nil || limit < 1 || limit > 500 {
			wrong("GET %s without a limit", r.URL)
		}
		if a.Page > 0 {
			limit = a.Page
		}
		items, meta := []object{}, object{"resourceVersion": "8"}
		for _, p := range a.Pods {
			if !p.matches(Namespace) {
				continue
			}
			if len(items) == limit {
				meta["continue"], meta["remainingItemCount"] = "more", 1
				break
			}
			items = append(items, p.object())
		}
		a.late(call)
		answer(w, http.StatusOK, object{"kind": "PodList", "apiVersion": "v1", "metadata": meta, "items": items})
		return
	}
	if r.Method == http.MethodDelete {
		a.late(call)
	}
	i := slices.IndexFunc(a.Pods, func(p Pod) bool { return p.Name == name && (p.Namespace == "" || p.Namespace == Namespace) })
	if i < 0 {
		Refuse(w, http.StatusNotFound, "NotFound")
		return
	}
	p := a.Pods[i]
	whole := p.object()
	whole["kind"], whole["apiVersion"] = "Pod", "v1"
	if r.Method == http.MethodDelete {
		if options.Preconditions.UID != "" && options.Preconditions.UID != p.UID {
			Refuse(w, http.StatusConflict, "Conflict")
			return
		}
		if p.Finalizer {
			a.Pods[i].Terminating = true
		} else {
			a.Pods = slices.Delete(slices.Clone(a.Pods), i, i+1)
		}
		if a.Replicas {
			a.Created++
			a.Pods = append(a.Pods, Pod{Name: fmt.Sprint("new-", a.Created), UID: fmt.Sprintf("uid-new-%04d", a.Created), Phase: "Pending", NotReady: true})
		}
	}
	answer(w, http.StatusOK, whole)
}
