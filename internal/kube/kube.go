// Package kube asks the Kubernetes API about the pods of one namespace, over plain net/http: it lists them, reads one, and deletes one.
// That is all the session manager may do there (its Role: get, list and delete on pods; platform design docs/adr/browser-layer2-design.md
// 2 and 8b, ADR-0001 D35), and there is no call for anything else.
//
// The server is believed because of its certificate, and only as far as that goes: how much of an answer is read is bounded, and a
// name, an identity or an address that does not look like one is an error of the whole answer, because the callers put them into
// paths and connect to them.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ServiceAccount is where the kubelet mounts the token of a pod that has one, and the authority of the API's certificate.
const ServiceAccount = "/var/run/secrets/kubernetes.io/serviceaccount"

const (
	// atMost is how many pods one answer is asked for. There are a handful; more are left only when nobody has taken the failed ones away.
	atMost = 200
	// maxList is what so many pods may take: about 10 KiB each, with room.
	maxList = 8 << 20
	maxPod  = 2 << 20 // no object of a cluster is larger
	maxFile = 1 << 20 // of the service account
)

// Pod is what is read of a pod.
type Pod struct {
	Name string
	UID  string // its identity: a pod of the same name that is made later has another
	IP   netip.Addr
	// Running and Ready are the kubelet's word. Going: it is being deleted, and that is never taken back.
	Running, Ready, Going bool
}

// Client asks about the pods of a namespace that a selector matches.
type Client struct {
	pods                     string // the URL of the pods of the namespace
	dir, namespace, selector string

	mu        sync.Mutex
	token, ca string // as they were read last
	http      *http.Client
}

var (
	namespaceShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	nameShape      = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	uidShape       = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`) // what a message to a pod can be bound to (internal/sessionwire)
	tokenShape     = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
	reasonShape    = regexp.MustCompile(`^[A-Za-z]{1,40}$`)
	// a selector is a list of label=value: a wrong one would be about other pods, and an empty one about all
	selectorShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9./_-]*=[A-Za-z0-9._-]+(,[A-Za-z0-9][A-Za-z0-9./_-]*=[A-Za-z0-9._-]+)*$`)
)

// New makes a client of the API at host:port, with the service account in dir: the files token and ca.crt of the projected volume.
func New(host, port, dir, namespace, selector string) (*Client, error) {
	switch {
	case host == "" || port == "":
		return nil, errors.New("not in a cluster: KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are not set")
	case !namespaceShape.MatchString(namespace):
		return nil, fmt.Errorf("%q is not the name of a namespace", namespace)
	case !selectorShape.MatchString(selector):
		return nil, fmt.Errorf("the selector %q is not label=value, or several with commas", selector)
	}
	c := &Client{pods: "https://" + net.JoinHostPort(host, port) + "/api/v1/namespaces/" + namespace + "/pods", dir: dir, namespace: namespace, selector: selector}
	_, _, err := c.account()
	return c, err
}

// account is the token as it is now, and a client for the authority that came with it: the kubelet writes both anew, the token well
// before it expires.
func (c *Client) account() (token string, _ *http.Client, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token, err = c.file("token"); err != nil {
		return "", nil, err
	}
	if token = strings.TrimSpace(token); !tokenShape.MatchString(token) {
		return "", nil, errors.New("the service account's token is not one")
	}
	if token == c.token {
		return token, c.http, nil
	}
	ca, err := c.file("ca.crt")
	if err != nil {
		return "", nil, err
	}
	if ca != c.ca {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(ca)) {
			return "", nil, errors.New("the service account's ca.crt holds no certificate")
		}
		if c.http != nil {
			c.http.CloseIdleConnections()
		}
		c.http = &http.Client{
			// not the environment's proxy, no redirect: the token would go there
			Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, MaxIdleConns: 2, IdleConnTimeout: time.Minute,
				TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 64 << 10, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	c.token, c.ca = token, ca
	return token, c.http, nil
}

func (c *Client) file(name string) (string, error) {
	f, err := os.Open(filepath.Join(c.dir, name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err == nil && len(b) > maxFile {
		err = fmt.Errorf("%s is too long", name)
	}
	return string(b), err
}

// Failure is a call that the API did not answer, or refused, or answered with something else than it should.
type Failure struct {
	Call   string // list, get or delete
	Status int    // 0: there was no answer that could be read
	Reason string // the API's word for it, if it is one: Forbidden
	Err    error
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return "to " + f.Call + " pods: " + f.Err.Error()
	}
	return strings.TrimSpace(fmt.Sprintf("to %s pods: the API answers %d %s", f.Call, f.Status, f.Reason))
}

func (f *Failure) Unwrap() error { return f.Err }

// call sends a request and reads the answer, of at most max bytes. An error is always a Failure.
func (c *Client) call(ctx context.Context, what, method, url string, in any, max int64) (status int, body []byte, err error) {
	failed := func(err error) (int, []byte, error) { return 0, nil, &Failure{Call: what, Err: err} }
	token, client, err := c.account()
	if err != nil {
		return failed(err)
	}
	var send []byte
	if in != nil {
		if send, err = json.Marshal(in); err != nil {
			return failed(err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(send))
	if err != nil {
		return failed(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return failed(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err == nil && int64(len(body)) > max {
		err = fmt.Errorf("an answer of more than %d bytes", max)
	}
	if err != nil {
		return failed(err)
	}
	return resp.StatusCode, body, nil
}

// refused is the failure of an answer with this status.
func refused(what string, status int, body []byte) *Failure {
	f := &Failure{Call: what, Status: status}
	var s struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &s) == nil && reasonShape.MatchString(s.Reason) {
		f.Reason = s.Reason
	}
	return f
}

// object is a pod as the API writes it, the few fields that are read.
type object struct {
	Metadata struct {
		Name      string  `json:"name"`
		Namespace string  `json:"namespace"`
		UID       string  `json:"uid"`
		Deletion  *string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase      string `json:"phase"`
		PodIP      string `json:"podIP"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func (c *Client) read(o object) (Pod, error) {
	m := o.Metadata
	switch {
	case !nameShape.MatchString(m.Name) || strings.Contains(m.Name, ".."):
		return Pod{}, errors.New("a pod without a name that is one")
	case !uidShape.MatchString(m.UID):
		return Pod{}, fmt.Errorf("the pod %s has no identity that is one", m.Name)
	case m.Namespace != c.namespace:
		return Pod{}, fmt.Errorf("the pod %s is of another namespace", m.Name)
	}
	p := Pod{Name: m.Name, UID: m.UID, Going: m.Deletion != nil, Running: o.Status.Phase == "Running"}
	for _, k := range o.Status.Conditions {
		p.Ready = p.Ready || k.Type == "Ready" && k.Status == "True"
	}
	if o.Status.PodIP != "" { // it has none before it is started
		ip, err := netip.ParseAddr(o.Status.PodIP)
		if ip = ip.Unmap(); err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() { // this process itself, or its node, is no pod
			return Pod{}, fmt.Errorf("the pod %s has an address that is none of a pod", m.Name)
		}
		p.IP = ip
	}
	return p, nil
}

// List is every pod there is, whatever its state. more: there are more of them than one answer holds. It is asked without a version, so
// that the answer is what is so now, and not what a cache of the API remembers.
func (c *Client) List(ctx context.Context) (pods []Pod, more bool, err error) {
	q := url.Values{"labelSelector": {c.selector}, "limit": {fmt.Sprint(atMost)}}
	status, body, err := c.call(ctx, "list", http.MethodGet, c.pods+"?"+q.Encode(), nil, maxList)
	if err != nil {
		return nil, false, err
	}
	if status != http.StatusOK {
		return nil, false, refused("list", status, body)
	}
	bad := func(err error) ([]Pod, bool, error) { return nil, false, &Failure{Call: "list", Err: err} }
	var l struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items *[]object `json:"items"`
	}
	if err := json.Unmarshal(body, &l); err != nil {
		return bad(errors.New("an answer that cannot be read"))
	}
	if l.Kind != "PodList" || l.Items == nil { // "no pods" has to be said: it is what the pods of before are measured by
		return bad(errors.New("an answer that is no list of pods"))
	}
	seen := map[string]bool{}
	for _, o := range *l.Items {
		p, err := c.read(o)
		if err != nil {
			return bad(err)
		}
		if seen["uid "+p.UID] || seen["name "+p.Name] {
			return bad(fmt.Errorf("the pod %s is in it twice", p.Name))
		}
		seen["uid "+p.UID], seen["name "+p.Name] = true, true
		pods = append(pods, p)
	}
	return pods, l.Metadata.Continue != "", nil
}

// Remove deletes the pod with this name, without a grace period, if it is the one with this identity, and makes sure that the API says
// so too: when it returns nil the pod is gone, or on its way out.
func (c *Client) Remove(ctx context.Context, name, uid string) error {
	if !nameShape.MatchString(name) || strings.Contains(name, "..") || !uidShape.MatchString(uid) {
		return &Failure{Call: "delete", Err: errors.New("no name or no identity of a pod")}
	}
	type fields = map[string]any
	status, body, err := c.call(ctx, "delete", http.MethodDelete, c.pods+"/"+name, fields{"apiVersion": "v1", "kind": "DeleteOptions", "gracePeriodSeconds": 0, "preconditions": fields{"uid": uid}}, maxPod)
	switch {
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return nil
	case status != http.StatusOK && status != http.StatusAccepted && status != http.StatusConflict: // 409: another pod has the name, or this one was being written
		return refused("delete", status, body)
	}
	status, body, err = c.call(ctx, "get", http.MethodGet, c.pods+"/"+name, nil, maxPod)
	switch {
	case err != nil:
		return err
	case status == http.StatusNotFound:
		return nil
	case status != http.StatusOK:
		return refused("get", status, body)
	}
	var o object
	if err := json.Unmarshal(body, &o); err != nil {
		return &Failure{Call: "get", Err: errors.New("an answer that cannot be read")}
	}
	p, err := c.read(o)
	switch {
	case err != nil:
		return &Failure{Call: "get", Err: err}
	case p.UID == uid && !p.Going:
		return &Failure{Call: "delete", Err: fmt.Errorf("the pod %s is still there", name)}
	}
	return nil
}
