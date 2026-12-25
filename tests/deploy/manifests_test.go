// Package deploy checks deploy/kubernetes for internal consistency and against the code, with no cluster involved: every
// object is named and in its namespace, every pod is hardened, the mounts, ports and settings agree with each other and with
// what the binaries read, nothing test-only is shipped, one pod has a credential for the cluster API and it is good for three verbs,
// the network policies are exactly the flows of the table below, and the proxy's egress policy excludes exactly the IPv4 addresses
// internal/addr refuses. What there may be is listed here (workloads, flows, kinds): a new object that nobody has thought about fails.
// It cannot show that a CNI enforces the policies: that is the platform's kind run (L1-4, L2-3b).
package deploy

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"idp-browser/internal/addr"
	"idp-browser/internal/manager"
)

const (
	dir = "../../deploy/kubernetes"
	ns  = "idp-browser"          // what the component runs
	sns = "idp-browser-sessions" // the session pods
)

// workload is what a Deployment has to be. There is no other Deployment, and no other pod.
type workload struct {
	name, component, namespace, container, image string
	command                                      string // empty: the image's own
	main                                         string // the program, whose settings the manifest may set
	user                                         int
	browser                                      bool     // it runs Chromium without its own sandbox: only under the RuntimeClass
	single                                       bool     // its state is in memory: one replica, and never two at once
	token                                        bool     // it has a credential for the cluster API
	secrets, configs                             []string // what it mounts
}

var workloads = []workload{
	{name: "idp-browser", component: "renderer", namespace: ns, container: "renderer", image: "idp-browser", main: "idp-browser", user: 10600, browser: true,
		secrets: []string{"idp-browser-proxy-admin-key"}, configs: []string{"idp-browser-caller-keys"}},
	{name: "idp-browser-proxy", component: "proxy", namespace: ns, container: "proxy", image: "idp-browser-proxy", main: "idp-browser-proxy", user: 10601, single: true,
		secrets: []string{"idp-browser-proxy-admin-key", "idp-browser-proxy-session-admin-key"}},
	{name: "idp-browser-sessions", component: "sessions", namespace: ns, container: "sessions", image: "idp-browser-proxy", command: "/idp-browser-sessions", main: "idp-browser-sessions", user: 10602, single: true, token: true,
		secrets: []string{"idp-browser-proxy-session-admin-key", "idp-browser-sessions-signing-key", "idp-browser-sessions-tag-key"},
		configs: []string{"idp-browser-gateway-caller-keys", "idp-browser-sessions-tenants"}},
	// no Secret: whoever takes over this browser finds nothing in the pod but a public key
	{name: "idp-browser-session", component: "session", namespace: sns, container: "session", image: "idp-browser", command: "/idp-browser-session", main: "idp-browser-session", user: 10600, browser: true,
		configs: []string{"idp-browser-session-manager-key"}},
}

// flows are all the network policies of the component: policy, direction, whose pods, peers, ports. What is not here is denied.
var flows = []string{
	"idp-browser/allow-dns: every pod of idp-browser -> kube-system/{k8s-app:kube-dns} : UDP 53, TCP 53",
	"idp-browser/renderer-ingress: renderer <- idp-web/{component:web} : 8590",
	"idp-browser/renderer-ingress: renderer <- observability/every pod : 9590",
	"idp-browser/renderer-egress: renderer -> {component:proxy} : 3128, 3129",
	"idp-browser/proxy-ingress: proxy <- {component:renderer} : 3128, 3129",
	"idp-browser/proxy-ingress: proxy <- observability/every pod : 9591",
	"idp-browser/proxy-ingress: proxy <- idp-browser-sessions/{component:session} : 3128",
	"idp-browser/proxy-ingress: proxy <- {component:sessions} : 3129",
	"idp-browser/proxy-egress: proxy -> 0.0.0.0/0 but 14 blocks : 443, 80", // the blocks: TestProxyEgressIsThePublicInternet...
	"idp-browser/sessions-ingress: sessions <- idp-mcp/{component:gateway} or idp-mcp/{component:registry} : 8595",
	"idp-browser/sessions-ingress: sessions <- observability/every pod : 9595",
	"idp-browser/sessions-egress: sessions -> 203.0.113.20/32 : 6443, 443", // the cluster API: a placeholder that the operator replaces
	"idp-browser/sessions-egress: sessions -> idp-browser-sessions/{component:session} : 8591",
	"idp-browser/sessions-egress: sessions -> {component:proxy} : 3129",
	"idp-browser-sessions/session-ingress: session <- idp-browser/{component:sessions} : 8591",
	"idp-browser-sessions/session-egress: session -> idp-browser/{component:proxy} : 3128",
}

type doc = map[string]any

func load(t *testing.T, name string) []doc {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	var out []doc
	for {
		var d doc
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d != nil {
			out = append(out, d)
		}
	}
}

func get(d any, path ...string) any {
	for _, p := range path {
		m, ok := d.(doc)
		if !ok {
			return nil
		}
		d = m[p]
	}
	return d
}

func str(d any, path ...string) string { s, _ := get(d, path...).(string); return s }
func list(d any, path ...string) []any { l, _ := get(d, path...).([]any); return l }
func name(d doc) string                { return str(d, "kind") + "/" + str(d, "metadata", "name") }

func strs(l []any) []string {
	var out []string
	for _, v := range l {
		out = append(out, v.(string))
	}
	sort.Strings(out)
	return out
}

type manifests struct {
	kust   doc
	docs   []doc
	byKind map[string][]doc
}

func loadAll(t *testing.T) *manifests {
	t.Helper()
	m := &manifests{kust: load(t, "kustomization.yaml")[0], byKind: map[string][]doc{}}
	for _, r := range list(m.kust, "resources") {
		for _, d := range load(t, r.(string)) {
			m.docs = append(m.docs, d)
			m.byKind[str(d, "kind")] = append(m.byKind[str(d, "kind")], d)
		}
	}
	return m
}

// each calls f with every Deployment and what it has to be.
func (m *manifests) each(t *testing.T, f func(w workload, dep doc, pod, container any)) {
	t.Helper()
	found := map[string]bool{}
	for _, d := range m.byKind["Deployment"] {
		i := slices.IndexFunc(workloads, func(w workload) bool {
			return w.name == str(d, "metadata", "name") && w.namespace == str(d, "metadata", "namespace")
		})
		if i < 0 {
			t.Errorf("%s in %s is not one of the workloads of this file", name(d), str(d, "metadata", "namespace"))
			continue
		}
		w := workloads[i]
		found[w.name] = true
		pod := get(d, "spec", "template", "spec")
		cs := list(pod, "containers")
		if len(cs) != 1 || get(pod, "initContainers") != nil || get(pod, "ephemeralContainers") != nil || str(cs[0], "name") != w.container {
			t.Fatalf("%s: it has one container, %s: %v", w.name, w.container, pod)
		}
		f(w, d, pod, cs[0])
	}
	if len(found) != len(workloads) {
		t.Errorf("of %d workloads there are only %v", len(workloads), found)
	}
}

// container is the one of the workload with this component.
func (m *manifests) container(t *testing.T, component string) (dep doc, pod, container any) {
	t.Helper()
	m.each(t, func(w workload, d doc, p, c any) {
		if w.component == component {
			dep, pod, container = d, p, c
		}
	})
	return dep, pod, container
}

func envOf(container any) map[string]string {
	out := map[string]string{}
	for _, e := range list(container, "env") {
		out[str(e, "name")] = str(e, "value")
	}
	return out
}

func TestKustomizationListsEveryFileAndUsesLabelsNotCommonLabels(t *testing.T) {
	m := loadAll(t)
	if m.kust["commonLabels"] != nil || m.kust["namespace"] != nil {
		t.Error("commonLabels rewrites NetworkPolicy peer selectors (idp-web, kube-dns), which then match nothing; a namespace here moves the session pods to the others")
	}
	for k := range m.kust {
		if !slices.Contains([]string{"apiVersion", "kind", "resources", "configMapGenerator", "labels", "replacements", "images"}, k) {
			t.Errorf("%s: the kustomization changes the objects that are checked here, or makes others", k)
		}
	}
	if l := list(m.kust, "labels"); len(l) != 1 || len(l[0].(doc)) != 2 || len(get(l[0], "pairs").(doc)) != 2 || get(l[0], "includeTemplates") != true { // includeSelectors: a selector cannot be changed later
		t.Errorf("labels: %v", l)
	}
	listed := map[string]bool{"kustomization.yaml": true}
	for _, r := range list(m.kust, "resources") {
		listed[r.(string)] = true
	}
	generated := list(m.kust, "configMapGenerator")
	if len(generated) != 1 || str(generated[0], "name") != "idp-browser-sessions-tenants" || str(generated[0], "namespace") != ns ||
		strings.Join(strs(list(generated[0], "files")), ",") != "tenants.yaml=sessions-tenants.yaml" {
		t.Errorf("generated: %v", generated)
	}
	listed["sessions-tenants.yaml"] = true
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !listed[e.Name()] {
			t.Errorf("%s is not used by the kustomization", e.Name())
		}
		if n := strings.ToLower(e.Name()); strings.Contains(n, "key") || strings.Contains(n, "secret") {
			t.Errorf("%s: a key or secret does not belong in the repository", e.Name())
		}
	}
	imgs := map[string]doc{}
	for _, i := range list(m.kust, "images") {
		imgs[str(i, "name")] = i.(doc)
	}
	for _, n := range []string{"idp-browser", "idp-browser-proxy"} {
		i := imgs[n]
		if i == nil || !strings.HasPrefix(str(i, "digest"), "sha256:") || !strings.HasPrefix(str(i, "newName"), "registry.example.com/idp/") {
			t.Errorf("the image %s is not a placeholder pinned by digest: %v", n, i)
		}
	}
	if len(imgs) != 2 || len(list(m.kust, "images")) != 2 {
		t.Errorf("images: %v", imgs)
	}
	// four programs, two images: the ones that are trusted are in the one without a browser
	m.each(t, func(w workload, _ doc, _, c any) {
		if str(c, "image") != w.image || strings.Join(strs(list(c, "command")), " ") != w.command || get(c, "args") != nil {
			t.Errorf("%s runs %v of the image %s, want %q of %s", w.name, get(c, "command"), str(c, "image"), w.command, w.image)
		}
	})
	for _, f := range []struct{ file, program string }{{"Dockerfile", "idp-browser"}, {"Dockerfile", "idp-browser-session"}, {"Dockerfile.proxy", "idp-browser-proxy"}, {"Dockerfile.proxy", "idp-browser-sessions"}} {
		b, err := os.ReadFile("../../deploy/" + f.file)
		if err != nil || !strings.Contains(string(b), "\nCOPY "+f.program+" /"+f.program+"\n") {
			t.Errorf("%s does not have %s: %v", f.file, f.program, err)
		}
	}
}

// kinds are the objects there are, and how many of each.
var kinds = map[string]int{"Namespace": 2, "ResourceQuota": 2, "ConfigMap": 1, "Deployment": 4, "Service": 3, "NetworkPolicy": 11, "ServiceAccount": 1, "Role": 1, "RoleBinding": 1}

func TestEveryManifestIsNamedAndInItsNamespace(t *testing.T) {
	m := loadAll(t)
	for _, d := range m.docs {
		if str(d, "apiVersion") == "" || str(d, "kind") == "" || str(d, "metadata", "name") == "" {
			t.Errorf("incomplete object: %v", d)
		}
		if got := str(d, "metadata", "namespace"); str(d, "kind") != "Namespace" && got != ns && got != sns {
			t.Errorf("%s: namespace %q", name(d), got)
		}
	}
	for k, l := range m.byKind {
		if len(l) != kinds[k] { // a Secret among them: the operator creates those
			t.Errorf("%d objects of the kind %s, want %d", len(l), k, kinds[k])
		}
	}
	for k, n := range kinds {
		if len(m.byKind[k]) != n {
			t.Errorf("%d objects of the kind %s, want %d", len(m.byKind[k]), k, n)
		}
	}
	for _, s := range m.byKind["Service"] { // the session pods have none: the manager speaks to a pod, not to one of them
		if str(s, "metadata", "namespace") != ns || get(s, "spec", "type") != nil || get(s, "spec", "externalIPs") != nil {
			t.Errorf("%s: %v", name(s), get(s, "spec"))
		}
	}
}

// quantity is a number of Kubernetes: 500m, 2, 4Gi.
func quantity(t *testing.T, v any) float64 {
	t.Helper()
	s := fmt.Sprint(v)
	for suffix, by := range map[string]float64{"m": 1e-3, "Mi": 1 << 20, "Gi": 1 << 30, "Ki": 1 << 10} {
		if n, ok := strings.CutSuffix(s, suffix); ok {
			f, err := strconv.ParseFloat(n, 64)
			if err != nil {
				t.Fatalf("%q is no quantity", s)
			}
			return f * by
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("%q is no quantity", s)
	}
	return f
}

func TestBothNamespacesAreRestrictedAndBounded(t *testing.T) {
	m := loadAll(t)
	labels := map[string]doc{}
	for _, n := range m.byKind["Namespace"] {
		labels[str(n, "metadata", "name")], _ = get(n, "metadata", "labels").(doc)
	}
	quotas := map[string]doc{}
	for _, q := range m.byKind["ResourceQuota"] {
		quotas[str(q, "metadata", "namespace")], _ = get(q, "spec", "hard").(doc)
		if get(q, "spec", "scopes") != nil || get(q, "spec", "scopeSelector") != nil {
			t.Errorf("%s is not about every pod", name(q))
		}
	}
	for _, n := range []string{ns, sns} {
		if labels[n]["pod-security.kubernetes.io/enforce"] != "restricted" {
			t.Errorf("namespace %s: labels %v", n, labels[n])
		}
		dd := policy(t, m, n, "default-deny")
		if len(get(dd, "spec", "podSelector").(doc)) != 0 || strings.Join(strs(list(dd, "spec", "policyTypes")), ",") != "Egress,Ingress" || get(dd, "spec", "ingress") != nil || get(dd, "spec", "egress") != nil {
			t.Errorf("namespace %s: no default-deny of both directions", n)
		}
		// Chromium is the platform's biggest memory user. The quota has room for every pod twice over where they are replaced, and is a bound for
		// the session pods: exactly the old ones and the new ones together
		need := map[string]float64{}
		m.each(t, func(w workload, d doc, _, c any) {
			if w.namespace != n {
				return
			}
			pods := float64(get(d, "spec", "replicas").(int))
			if n == sns {
				pods *= 2
			}
			need["pods"] += pods
			for _, r := range []string{"requests", "limits"} {
				for _, k := range []string{"cpu", "memory"} {
					need[r+"."+k] += pods * quantity(t, get(c, "resources", r, k))
				}
			}
		})
		for k, v := range need {
			if has := quotas[n][k]; has == nil || quantity(t, has) < v || n == sns && quantity(t, has) != v {
				t.Errorf("namespace %s: the quota of %s is %v, and its pods need %v", n, k, has, v)
			}
		}
	}
	// the gateway reaches the namespaces with this label: the session manager's, and never the one of the session pods
	if labels[ns]["idp-mcp/mcp-upstream"] != "true" || labels[sns]["idp-mcp/mcp-upstream"] != nil {
		t.Errorf("idp-mcp/mcp-upstream: %v, %v", labels[ns], labels[sns])
	}
}

func TestEveryPodIsHardened(t *testing.T) {
	m := loadAll(t)
	m.each(t, func(w workload, dep doc, pod, c any) {
		if get(pod, "enableServiceLinks") != false || get(pod, "hostNetwork") != nil || get(pod, "hostPID") != nil || get(pod, "hostIPC") != nil || get(pod, "shareProcessNamespace") != nil {
			t.Errorf("%s: service links or host namespaces", w.name)
		}
		if get(pod, "securityContext", "runAsNonRoot") != true || get(pod, "securityContext", "runAsUser") != w.user || get(pod, "securityContext", "runAsGroup") != w.user ||
			str(pod, "securityContext", "seccompProfile", "type") != "RuntimeDefault" {
			t.Errorf("%s: pod security context %v", w.name, get(pod, "securityContext"))
		}
		sc := get(c, "securityContext")
		if get(sc, "allowPrivilegeEscalation") != false || get(sc, "readOnlyRootFilesystem") != true || get(sc, "privileged") != nil || get(sc, "runAsUser") != nil || get(sc, "seccompProfile") != nil ||
			strings.Join(strs(list(sc, "capabilities", "drop")), ",") != "ALL" || list(sc, "capabilities", "add") != nil ||
			get(c, "resources", "limits", "memory") == nil || get(c, "resources", "limits", "cpu") == nil ||
			get(c, "resources", "requests", "memory") == nil || get(c, "resources", "requests", "cpu") == nil {
			t.Errorf("%s: container %v", w.name, c)
		}
		// the pods, the Service and the policies mean the same
		for _, at := range [][]string{{"metadata", "labels"}, {"spec", "selector", "matchLabels"}, {"spec", "template", "metadata", "labels"}} {
			if l, _ := get(dep, at...).(doc); len(l) != 1 || l["app.kubernetes.io/component"] != w.component {
				t.Errorf("%s: %v is %v", w.name, at, l)
			}
		}
		if single := str(dep, "spec", "strategy", "type") == "Recreate" && get(dep, "spec", "replicas") == 1; single != w.single {
			t.Errorf("%s: %v replicas, strategy %v: what is kept in memory (the proxy's registrations, the manager's sessions and the pods it used) must not be in two pods at once",
				w.name, get(dep, "spec", "replicas"), get(dep, "spec", "strategy"))
		}
	})
	// the calls under way have 20 s, and then every session is ended: the proxy, the pod, its deletion (cmd/idp-browser-sessions)
	if _, pod, _ := m.container(t, "sessions"); get(pod, "terminationGracePeriodSeconds") == nil || get(pod, "terminationGracePeriodSeconds").(int) < 40 {
		t.Errorf("the session manager has %v s to end its sessions", get(pod, "terminationGracePeriodSeconds"))
	}
}

// The Deployments of layer 2 but for the number of the pods. Whatever is added to one of them (a name server, another host in /etc/hosts, a
// priority, a toleration, an annotation that a runtime or a CNI reads) stands here first.
const sessionsDeployment = `
strategy: {type: Recreate}
selector: {matchLabels: {app.kubernetes.io/component: sessions}}
template:
  metadata: {labels: {app.kubernetes.io/component: sessions}}
  spec:
    serviceAccountName: idp-browser-sessions
    automountServiceAccountToken: true
    enableServiceLinks: false
    terminationGracePeriodSeconds: 60
    dnsConfig: {options: [{name: ndots, value: "1"}]}
    securityContext: {runAsNonRoot: true, runAsUser: 10602, runAsGroup: 10602, seccompProfile: {type: RuntimeDefault}}
    containers:
      - name: sessions
        image: idp-browser-proxy
        command: [/idp-browser-sessions]
        ports: [{name: mcp, containerPort: 8595}, {name: ops, containerPort: 9595}]
        env:
          - {name: IDP_BROWSER_SESSIONS_LISTEN, value: "0.0.0.0:8595"}
          - {name: IDP_BROWSER_SESSIONS_METRICS, value: "0.0.0.0:9595"}
          - {name: IDP_BROWSER_PRIVATE_NETWORK, value: "true"}
          - {name: IDP_BROWSER_SESSIONS_CALLER_KEYS_FILE, value: /etc/idp/gateway/caller.pub}
          - {name: IDP_BROWSER_SESSIONS_CALLER_AUDIENCE, value: "http://idp-browser-sessions.idp-browser.svc.cluster.local:8595/mcp"}
          - {name: IDP_BROWSER_SESSIONS_SIGNING_KEY_FILE, value: /etc/idp/signing/manager.key}
          - {name: IDP_BROWSER_SESSIONS_KUBE_NAMESPACE, value: idp-browser-sessions}
          - {name: IDP_BROWSER_SESSIONS_KUBE_SELECTOR, value: app.kubernetes.io/component=session}
          - {name: IDP_BROWSER_SESSIONS_KUBE_PORT, value: "8591"}
          - {name: IDP_BROWSER_SESSIONS_PROXY, value: "idp-browser-proxy.idp-browser.svc.cluster.local:3128"}
          - {name: IDP_BROWSER_SESSIONS_PROXY_ADMIN, value: "http://idp-browser-proxy.idp-browser.svc.cluster.local:3129"}
          - {name: IDP_BROWSER_SESSIONS_PROXY_ADMIN_KEY_FILE, value: /etc/idp/proxy-sessions/session-admin.key}
          - {name: IDP_BROWSER_SESSIONS_TAG_KEY_FILE, value: /etc/idp/tag/tag.key}
          - {name: IDP_BROWSER_SESSIONS_TENANTS_FILE, value: /etc/idp/tenants/tenants.yaml}
        readinessProbe: {httpGet: {path: /readyz, port: ops}, periodSeconds: 5, timeoutSeconds: 5}
        livenessProbe: {httpGet: {path: /healthz, port: ops}, periodSeconds: 20}
        resources: {requests: {cpu: 50m, memory: 128Mi}, limits: {cpu: "1", memory: 512Mi}}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
        volumeMounts:
          - {name: gateway-caller-keys, mountPath: /etc/idp/gateway, readOnly: true}
          - {name: signing-key, mountPath: /etc/idp/signing, readOnly: true}
          - {name: session-admin-key, mountPath: /etc/idp/proxy-sessions, readOnly: true}
          - {name: tag-key, mountPath: /etc/idp/tag, readOnly: true}
          - {name: tenants, mountPath: /etc/idp/tenants, readOnly: true}
    volumes:
      - {name: gateway-caller-keys, configMap: {name: idp-browser-gateway-caller-keys}}
      - {name: signing-key, secret: {secretName: idp-browser-sessions-signing-key}}
      - {name: session-admin-key, secret: {secretName: idp-browser-proxy-session-admin-key}}
      - {name: tag-key, secret: {secretName: idp-browser-sessions-tag-key}}
      - {name: tenants, configMap: {name: idp-browser-sessions-tenants}}
`

const sessionDeployment = `
strategy: {type: RollingUpdate, rollingUpdate: {maxSurge: 1, maxUnavailable: 0}}
selector: {matchLabels: {app.kubernetes.io/component: session}}
template:
  metadata: {labels: {app.kubernetes.io/component: session}}
  spec:
    runtimeClassName: gvisor
    automountServiceAccountToken: false
    enableServiceLinks: false
    terminationGracePeriodSeconds: 15
    securityContext: {runAsNonRoot: true, runAsUser: 10600, runAsGroup: 10600, seccompProfile: {type: RuntimeDefault}}
    containers:
      - name: session
        image: idp-browser
        command: [/idp-browser-session]
        ports: [{name: messages, containerPort: 8591}]
        env:
          - {name: IDP_BROWSER_SESSION_LISTEN, value: "0.0.0.0:8591"}
          - {name: IDP_BROWSER_PRIVATE_NETWORK, value: "true"}
          - {name: IDP_BROWSER_SESSION_MANAGER_KEY_FILE, value: /etc/idp/manager/manager.pub}
          - {name: POD_UID, valueFrom: {fieldRef: {fieldPath: metadata.uid}}}
          - {name: IDP_BROWSER_SESSION_WRITABLE_DIRS, value: "/profile,/tmp,/dev/shm"}
          - {name: IDP_BROWSER_NO_SANDBOX, value: "true"}
          - {name: IDP_BROWSER_ISOLATED_BY, value: gvisor}
        readinessProbe: {httpGet: {path: /v1/identity, port: messages}, periodSeconds: 3, timeoutSeconds: 3}
        livenessProbe: {httpGet: {path: /v1/identity, port: messages}, periodSeconds: 20, timeoutSeconds: 5, failureThreshold: 6}
        resources: {requests: {cpu: 500m, memory: 1Gi}, limits: {cpu: "2", memory: 4Gi}}
        securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
        volumeMounts:
          - {name: profile, mountPath: /profile}
          - {name: tmp, mountPath: /tmp}
          - {name: shm, mountPath: /dev/shm}
          - {name: manager-key, mountPath: /etc/idp/manager, readOnly: true}
    volumes:
      - {name: profile, emptyDir: {sizeLimit: 2Gi}}
      - {name: tmp, emptyDir: {medium: Memory, sizeLimit: 256Mi}}
      - {name: shm, emptyDir: {medium: Memory, sizeLimit: 64Mi}}
      - {name: manager-key, configMap: {name: idp-browser-session-manager-key}}
`

// leaves writes every value of a document with the way to it.
func leaves(at string, v any, out map[string]string) {
	switch v := v.(type) {
	case doc:
		out[at] = "fields"
		for k, w := range v {
			leaves(at+"."+k, w, out)
		}
	case []any:
		out[at] = "a list"
		for i, w := range v {
			leaves(fmt.Sprintf("%s[%d]", at, i), w, out)
		}
	default:
		out[at] = fmt.Sprintf("%T %v", v, v)
	}
}

func TestThePodsOfLayer2AreExactlyThese(t *testing.T) {
	m := loadAll(t)
	for component, text := range map[string]string{"sessions": sessionsDeployment, "session": sessionDeployment} {
		var want doc
		if err := yaml.Unmarshal([]byte(text), &want); err != nil {
			t.Fatal(err)
		}
		dep, _, _ := m.container(t, component)
		is, wanted := map[string]string{}, map[string]string{}
		leaves("spec", dep["spec"], is)
		leaves("spec", want, wanted)
		delete(is, "spec.replicas") // the quota follows it (TestBothNamespacesAreRestrictedAndBounded), and one manager is one (TestEveryPodIsHardened)
		if md, _ := dep["metadata"].(doc); len(md) != 3 {
			t.Errorf("%s: metadata %v, want the name, the namespace and the labels", component, md)
		}
		for at, v := range is {
			if wanted[at] != v {
				t.Errorf("%s: %s is %s, want %q", component, at, v, wanted[at])
			}
		}
		for at, v := range wanted {
			if is[at] == "" {
				t.Errorf("%s: %s is gone, want %s", component, at, v)
			}
		}
	}
}

// ADR-0001 D34: one pod has a credential for the cluster API. With it the session pods can be listed, read and deleted, and nothing else can be done.
func TestOneCredentialForTheClusterAPIAndThreeVerbs(t *testing.T) {
	m := loadAll(t)
	const account = "idp-browser-sessions"
	sa, role, binding := m.byKind["ServiceAccount"][0], m.byKind["Role"][0], m.byKind["RoleBinding"][0]
	if str(sa, "metadata", "name") != account || str(sa, "metadata", "namespace") != ns || get(sa, "automountServiceAccountToken") != false || sa["secrets"] != nil || sa["imagePullSecrets"] != nil {
		t.Errorf("service account %v", sa)
	}
	rules := list(role, "rules")
	if str(role, "metadata", "namespace") != sns || len(rules) != 1 {
		t.Fatalf("role %v: it is about the namespace of the session pods, and one rule", role)
	}
	rule := rules[0].(doc)
	if len(rule) != 3 || strings.Join(strs(list(rule, "apiGroups")), ",") != "" || len(list(rule, "apiGroups")) != 1 ||
		strings.Join(strs(list(rule, "resources")), ",") != "pods" || strings.Join(strs(list(rule, "verbs")), ",") != "delete,get,list" {
		t.Errorf("the rule is %v, want get, list and delete on pods", rule)
	}
	ref, _ := binding["roleRef"].(doc)
	who := list(binding, "subjects")
	if str(binding, "metadata", "namespace") != sns || len(ref) != 3 || ref["kind"] != "Role" || ref["name"] != str(role, "metadata", "name") || ref["apiGroup"] != "rbac.authorization.k8s.io" ||
		len(who) != 1 || str(who[0], "kind") != "ServiceAccount" || str(who[0], "name") != account || str(who[0], "namespace") != ns {
		t.Errorf("the role is bound so: %v", binding)
	}
	m.each(t, func(w workload, _ doc, pod, _ any) {
		if get(pod, "automountServiceAccountToken") != w.token || (get(pod, "serviceAccountName") == account) != w.token || !w.token && get(pod, "serviceAccountName") != nil || get(pod, "serviceAccount") != nil {
			t.Errorf("%s: token mounted: %v, account %v", w.name, get(pod, "automountServiceAccountToken"), get(pod, "serviceAccountName"))
		}
	})
}

// ADR-0001 D9: Chromium's sandbox is off only under gVisor or Kata, and the pod says which, in the object and in the setting.
func TestWhatRunsChromiumRunsUnderARuntimeClassThatIsTheSandboxAndSaysSo(t *testing.T) {
	m := loadAll(t)
	// the settings file is the one place the two are chosen, and the kustomization copies both into the objects
	settings := m.byKind["ConfigMap"][0]
	class, by := str(settings, "data", "runtimeClass"), str(settings, "data", "isolatedBy")
	if str(settings, "metadata", "name") != "idp-browser-settings" || class == "" || by != "gvisor" && by != "kata" {
		t.Fatalf("settings: %v", settings)
	}
	copied := map[string]bool{}
	for _, r := range list(m.kust, "replacements") {
		if str(r, "source", "kind") != "ConfigMap" || str(r, "source", "name") != "idp-browser-settings" {
			t.Errorf("a replacement from %v", get(r, "source"))
		}
		for _, to := range list(r, "targets") {
			for _, f := range list(to, "fieldPaths") {
				copied[str(r, "source", "fieldPath")+" "+str(to, "select", "kind")+" "+str(to, "select", "name")+" "+f.(string)] = true
			}
		}
	}
	browsers := 0
	m.each(t, func(w workload, _ doc, pod, c any) {
		env := envOf(c)
		if !w.browser {
			if get(pod, "runtimeClassName") != nil || env["IDP_BROWSER_NO_SANDBOX"] != "" || env["IDP_BROWSER_ISOLATED_BY"] != "" {
				t.Errorf("%s runs no browser: %v %v", w.name, get(pod, "runtimeClassName"), env)
			}
			return
		}
		browsers++
		if str(pod, "runtimeClassName") != class {
			t.Errorf("%s: runtimeClassName %q, the settings have %q: with --no-sandbox the RuntimeClass is the only sandbox", w.name, str(pod, "runtimeClassName"), class)
		}
		if env["IDP_BROWSER_NO_SANDBOX"] != "true" || env["IDP_BROWSER_ISOLATED_BY"] != by {
			t.Errorf("%s: --no-sandbox %q, isolated by %q, the settings have %q", w.name, env["IDP_BROWSER_NO_SANDBOX"], env["IDP_BROWSER_ISOLATED_BY"], by)
		}
		for _, want := range []string{"data.runtimeClass Deployment " + w.name + " spec.template.spec.runtimeClassName",
			"data.isolatedBy Deployment " + w.name + " spec.template.spec.containers.[name=" + w.container + "].env.[name=IDP_BROWSER_ISOLATED_BY].value"} {
			if !copied[want] {
				t.Errorf("the kustomization does not copy %s", want)
			}
		}
	})
	if browsers != 2 || len(copied) != 2*browsers {
		t.Errorf("%d pods with a browser, copied: %v", browsers, copied)
	}
}

// What the binaries read: every setting a manifest sets is one that its program knows, and the files it points to are mounted, from exactly the
// Secrets and ConfigMaps that the pod is to have.
func TestSettingsAreKnownToTheCodeAndTheirFilesAreMounted(t *testing.T) {
	m := loadAll(t)
	env := map[string]map[string]string{}
	port := map[string]int{}
	m.each(t, func(w workload, _ doc, pod, c any) {
		src, err := os.ReadFile("../../cmd/" + w.main + "/main.go")
		if err != nil {
			t.Fatal(err)
		}
		known := map[string]bool{}
		for _, v := range regexp.MustCompile(`\b(IDP_BROWSER_[A-Z_]+|POD_UID)\b`).FindAllString(string(src), -1) {
			known[v] = true
		}
		mounts := map[string]string{}
		for _, v := range list(c, "volumeMounts") {
			mounts[str(v, "name")] = str(v, "mountPath")
			if get(v, "subPath") != nil || get(v, "mountPropagation") != nil {
				t.Errorf("%s: %v", w.name, v)
			}
		}
		var secrets, configs []string
		volumes := map[string]bool{}
		for _, v := range list(pod, "volumes") {
			volumes[str(v, "name")] = true
			secret, config, empty := get(v, "secret"), get(v, "configMap"), get(v, "emptyDir")
			switch {
			case len(v.(doc)) != 2 || secret == nil && config == nil && empty == nil:
				t.Errorf("%s: a volume of another kind: %v", w.name, v)
			case secret != nil:
				secrets = append(secrets, str(secret, "secretName"))
			case config != nil:
				configs = append(configs, str(config, "name"))
			}
			if mounts[str(v, "name")] == "" {
				t.Errorf("%s: the volume %s is not mounted", w.name, str(v, "name"))
			}
			for _, mount := range list(c, "volumeMounts") {
				if str(mount, "name") == str(v, "name") && (get(mount, "readOnly") == true) != (empty == nil) {
					t.Errorf("%s: %v", w.name, mount)
				}
			}
		}
		slices.Sort(secrets)
		slices.Sort(configs)
		if !slices.Equal(secrets, w.secrets) || !slices.Equal(configs, w.configs) {
			t.Errorf("%s mounts the Secrets %v and the ConfigMaps %v, want %v and %v", w.name, secrets, configs, w.secrets, w.configs)
		}
		if get(c, "envFrom") != nil || get(pod, "imagePullSecrets") != nil {
			t.Errorf("%s: envFrom or imagePullSecrets", w.name)
		}
		for n := range mounts {
			if !volumes[n] {
				t.Errorf("%s: mount %s has no volume", w.name, n)
			}
		}
		env[w.component] = envOf(c)
		for _, e := range list(c, "env") {
			if from := get(e, "valueFrom"); from != nil && (str(e, "name") != "POD_UID" || len(from.(doc)) != 1 || str(from, "fieldRef", "fieldPath") != "metadata.uid") {
				t.Errorf("%s: %v: a secret is never in the environment", w.name, e)
			}
		}
		if len(env[w.component]) != len(list(c, "env")) {
			t.Errorf("%s: a setting is there twice", w.name)
		}
		for k, v := range env[w.component] {
			if !known[k] {
				t.Errorf("%s: %s is not a setting of the code", w.name, k)
			}
			if strings.HasSuffix(k, "_FILE") {
				ok := false
				for _, p := range mounts {
					ok = ok || strings.HasPrefix(v, p+"/")
				}
				if !ok {
					t.Errorf("%s: %s=%s is not under a mount", w.name, k, v)
				}
			}
		}
		// the ports the probes and the services use are declared
		declared := map[string]bool{}
		for _, p := range list(c, "ports") {
			declared[str(p, "name")] = true
			port[w.component+" "+str(p, "name")] = get(p, "containerPort").(int)
			if get(p, "hostPort") != nil {
				t.Errorf("%s: a port of the node", w.name)
			}
		}
		for _, probe := range []string{"readinessProbe", "livenessProbe"} {
			if p := str(c, probe, "httpGet", "port"); !declared[p] {
				t.Errorf("%s: %s uses port %q", w.name, probe, p)
			}
		}
		for _, s := range m.byKind["Service"] {
			if str(s, "spec", "selector", "app.kubernetes.io/component") != w.component {
				continue
			}
			for _, p := range list(s, "spec", "ports") {
				if n := str(p, "targetPort"); port[w.component+" "+n] != get(p, "port") {
					t.Errorf("%s: %v leads to no port of %s", name(s), p, w.name)
				}
			}
		}
	})
	const proxy, admin = "idp-browser-proxy.idp-browser.svc.cluster.local:3128", "http://idp-browser-proxy.idp-browser.svc.cluster.local:3129"
	r, p, s, pod := env["renderer"], env["proxy"], env["sessions"], env["session"]
	if r["IDP_BROWSER_PROXY"] != proxy || r["IDP_BROWSER_PROXY_ADMIN"] != admin || r["IDP_BROWSER_CALLER_AUDIENCE"] != "http://idp-browser.idp-browser.svc.cluster.local:8590/render" {
		t.Errorf("renderer settings %v", r)
	}
	for k, want := range map[string]string{
		"PROXY": proxy, "PROXY_ADMIN": admin, "CALLER_AUDIENCE": "http://idp-browser-sessions.idp-browser.svc.cluster.local:8595/mcp", "LISTEN": "0.0.0.0:8595", "METRICS": "0.0.0.0:9595",
		"KUBE_NAMESPACE": sns, "KUBE_SELECTOR": "app.kubernetes.io/component=session", "KUBE_PORT": "8591", "PODS": "",
	} {
		if got := s["IDP_BROWSER_SESSIONS_"+k]; got != want {
			t.Errorf("session manager: %s is %q, want %q", k, got, want)
		}
	}
	if port["sessions mcp"] != 8595 || port["sessions ops"] != 9595 || port["session messages"] != 8591 || pod["IDP_BROWSER_SESSION_LISTEN"] != "0.0.0.0:8591" {
		t.Errorf("ports %v", port)
	}
	if s["IDP_BROWSER_SESSIONS_PROXY_ADMIN_KEY_FILE"] != p["IDP_BROWSER_PROXY_SESSION_ADMIN_KEY_FILE"] || p["IDP_BROWSER_PROXY_SESSION_ADMIN_KEY_FILE"] == p["IDP_BROWSER_PROXY_ADMIN_KEY_FILE"] {
		t.Errorf("the session manager's key at the proxy: %q here, %q there", s["IDP_BROWSER_SESSIONS_PROXY_ADMIN_KEY_FILE"], p["IDP_BROWSER_PROXY_SESSION_ADMIN_KEY_FILE"])
	}
	// the proxy's own list of ports is everybody's
	for c, e := range env {
		if p["IDP_BROWSER_PORTS"] != "80,443" || e["IDP_BROWSER_PORTS"] != "" && e["IDP_BROWSER_PORTS"] != p["IDP_BROWSER_PORTS"] {
			t.Errorf("ports: proxy %q, %s %q", p["IDP_BROWSER_PORTS"], c, e["IDP_BROWSER_PORTS"])
		}
	}
	for _, s := range m.byKind["Service"] {
		if str(s, "metadata", "name") == "idp-browser-proxy" && str(s, "spec", "sessionAffinity") != "ClientIP" {
			t.Error("the proxy Service has no ClientIP affinity: a render's registration and its requests may reach different pods")
		}
		if str(s, "metadata", "name") == "idp-browser-sessions" && get(s, "spec", "publishNotReadyAddresses") != true {
			t.Error("without the cluster API the session manager is not ready: the sessions there are would be cut off, and a new one could not be refused")
		}
	}
}

// ADR-0001 D37: the pod is told all the directories that can be written to, which are its volumes, and starts only when that is true. The mark of
// the claim is in the profile directory, and has to outlive the container.
func TestASessionPodIsToldAllThatCanBeWrittenToAndWhoItIs(t *testing.T) {
	m := loadAll(t)
	_, pod, c := m.container(t, "session")
	env := envOf(c)
	empty := map[string]any{}
	for _, v := range list(pod, "volumes") {
		if e := get(v, "emptyDir"); e != nil {
			empty[str(v, "name")] = e
		}
	}
	var writable []string
	for _, v := range list(c, "volumeMounts") {
		e := empty[str(v, "name")]
		if e == nil {
			continue
		}
		writable = append(writable, str(v, "mountPath"))
		if get(e, "sizeLimit") == nil {
			t.Errorf("%s has no limit", str(v, "mountPath"))
		}
		if str(v, "mountPath") == "/profile" && get(e, "medium") != nil {
			t.Error("the profile directory is in memory: that its mark outlives the container under gVisor was not shown")
		}
	}
	if got := env["IDP_BROWSER_SESSION_WRITABLE_DIRS"]; got != strings.Join(writable, ",") || !slices.Contains(writable, "/profile") || !slices.Contains(writable, "/dev/shm") {
		t.Errorf("told %q, and what can be written to is %q", got, writable)
	}
	if env["IDP_BROWSER_PROFILE_DIR"] != "" && env["IDP_BROWSER_PROFILE_DIR"] != "/profile" {
		t.Errorf("the profile is in %s", env["IDP_BROWSER_PROFILE_DIR"])
	}
	uid := false
	for _, e := range list(c, "env") {
		uid = uid || str(e, "name") == "POD_UID" && str(e, "valueFrom", "fieldRef", "fieldPath") == "metadata.uid"
	}
	if !uid {
		t.Error("the pod does not know its UID: the manager would take it for a stranger")
	}
}

func TestAsShippedNobodyMayBrowse(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(dir, "sessions-tenants.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tenants, err := manager.ParseTenants(b)
	if err != nil || tenants.Enabled() != 0 || tenants.For("anybody").Enabled {
		t.Errorf("%v: %+v", err, tenants)
	}
}

func TestNothingTestOnlyIsShipped(t *testing.T) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "IDP_BROWSER_TEST_ORIGINS") && !(e.Name() == "renderer.yaml" && strings.Contains(line, "Never IDP_BROWSER_TEST_ORIGINS")) {
				t.Errorf("%s:%d mentions IDP_BROWSER_TEST_ORIGINS: %s", e.Name(), i+1, line)
			}
			if strings.Contains(line, "SSL_CERT_") { // it takes the place of every public root
				t.Errorf("%s:%d: roots of its own: %s", e.Name(), i+1, line)
			}
			if strings.Contains(strings.ToLower(line), "spki") || strings.Contains(line, "ignore-certificate-errors") {
				t.Errorf("%s:%d: a certificate exception: %s", e.Name(), i+1, line)
			}
		}
	}
	loadAll(t).each(t, func(w workload, _ doc, _, c any) {
		for k := range envOf(c) {
			if strings.Contains(k, "TEST") {
				t.Errorf("%s ships %s", w.name, k)
			}
		}
	})
}

var secretish = regexp.MustCompile(`(?i)(BEGIN [A-Z ]*(PRIVATE|PUBLIC) KEY|[A-Za-z0-9+/]{40,}={0,2}$)`)

func TestNoKeyMaterialInTheFiles(t *testing.T) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		for i, line := range strings.Split(string(b), "\n") {
			if secretish.MatchString(strings.TrimSpace(line)) && !strings.Contains(line, "sha256:") {
				t.Errorf("%s:%d looks like key material", e.Name(), i+1)
			}
		}
	}
}

func policy(t *testing.T, m *manifests, namespace, name string) doc {
	t.Helper()
	for _, p := range m.byKind["NetworkPolicy"] {
		if str(p, "metadata", "name") == name && str(p, "metadata", "namespace") == namespace {
			return p
		}
	}
	t.Fatalf("no policy %s in %s", name, namespace)
	return nil
}

func ports(rule any) []int {
	var out []int
	for _, p := range list(rule, "ports") {
		out = append(out, get(p, "port").(int))
	}
	sort.Ints(out)
	return out
}

func component(p doc) string {
	sel, _ := get(p, "spec", "podSelector", "matchLabels").(doc)
	s, _ := sel["app.kubernetes.io/component"].(string)
	return s
}

// selected writes a selector of pods in short: one label, or everything. Whatever else is in it stands there as it is, and is then not in the table.
func selected(sel any) string {
	d, _ := sel.(doc)
	if d != nil && len(d) == 0 {
		return "every pod"
	}
	labels, _ := d["matchLabels"].(doc)
	if len(d) == 1 && len(labels) == 1 {
		for k, v := range labels {
			return fmt.Sprintf("{%s:%v}", strings.TrimPrefix(k, "app.kubernetes.io/"), v)
		}
	}
	return fmt.Sprintf("%v", sel)
}

// peer writes who a rule is about: a pod selector alone is of the policy's own namespace, a namespace alone is every pod of it.
func peer(p any) string {
	d, _ := p.(doc)
	block, _ := d["ipBlock"].(doc)
	if len(d) == 1 && block != nil {
		if except, _ := block["except"].([]any); len(except) > 0 && len(block) == 2 {
			return fmt.Sprintf("%v but %d blocks", block["cidr"], len(except))
		} else if len(block) == 1 {
			return fmt.Sprint(block["cidr"])
		}
	}
	space, _ := get(d, "namespaceSelector", "matchLabels").(doc)
	where, named := space["kubernetes.io/metadata.name"].(string)
	named = named && len(space) == 1 && len(get(d, "namespaceSelector").(doc)) == 1
	switch {
	case len(d) == 1 && d["podSelector"] != nil:
		return selected(d["podSelector"])
	case len(d) == 1 && named:
		return where + "/every pod"
	case len(d) == 2 && named && d["podSelector"] != nil:
		return where + "/" + selected(d["podSelector"])
	}
	return fmt.Sprintf("%v", p)
}

// The rule of ADR-0001 D12 and D37, as a table: every rule of every policy is a line of it, and every line is there.
func TestNetworkPoliciesAreExactlyTheFlowsOfTheTable(t *testing.T) {
	m := loadAll(t)
	var got []string
	for _, p := range m.byKind["NetworkPolicy"] {
		space, n := str(p, "metadata", "namespace"), str(p, "metadata", "name")
		who := strings.TrimSuffix(strings.TrimPrefix(selected(get(p, "spec", "podSelector")), "{component:"), "}")
		if who == "every pod" {
			who += " of " + space
		}
		types := strs(list(p, "spec", "policyTypes"))
		rules := 0
		for _, d := range []struct{ kind, field, key, arrow string }{{"Ingress", "ingress", "from", "<-"}, {"Egress", "egress", "to", "->"}} {
			for _, r := range list(p, "spec", d.field) {
				rules++
				if !slices.Contains(types, d.kind) {
					t.Errorf("%s/%s has rules of %s and is not of that type", space, n, d.kind)
				}
				var peers, ports []string
				for _, x := range list(r, d.key) {
					peers = append(peers, peer(x))
				}
				if len(peers) == 0 {
					peers = []string{"EVERYBODY"}
				}
				for _, x := range list(r, "ports") {
					s := fmt.Sprint(get(x, "port"))
					if str(x, "protocol") != "TCP" || get(x, "port") == 53 {
						s = str(x, "protocol") + " " + s
					}
					if get(x, "endPort") != nil {
						s += fmt.Sprintf(" to %v", get(x, "endPort"))
					}
					ports = append(ports, s)
				}
				if len(ports) == 0 {
					ports = []string{"EVERY PORT"}
				}
				got = append(got, fmt.Sprintf("%s/%s: %s %s %s : %s", space, n, who, d.arrow, strings.Join(peers, " or "), strings.Join(ports, ", ")))
			}
		}
		if rules == 0 && n != "default-deny" {
			t.Errorf("%s/%s has no rule", space, n)
		}
	}
	for _, f := range got {
		if !slices.Contains(flows, f) {
			t.Errorf("a flow that is not in the table: %s", f)
		}
	}
	for _, f := range flows {
		if !slices.Contains(got, f) {
			t.Errorf("a flow of the table that no policy has: %s", f)
		}
	}
	if len(got) != len(flows) {
		t.Errorf("%d rules, and %d in the table", len(got), len(flows))
	}
}

func TestProxyEgressIsThePublicInternetOnTheListedPortsAndIPv4Only(t *testing.T) {
	m := loadAll(t)
	pe := policy(t, m, ns, "proxy-egress")
	if component(pe) != "proxy" {
		t.Errorf("selects %q", component(pe))
	}
	eg := list(pe, "spec", "egress")
	if len(eg) != 1 || len(list(eg[0], "to")) != 1 {
		t.Fatalf("egress %v", eg)
	}
	to := list(eg[0], "to")[0]
	if get(to, "namespaceSelector") != nil || get(to, "podSelector") != nil || str(to, "ipBlock", "cidr") != "0.0.0.0/0" {
		t.Fatalf("egress peer %v: IPv4 addresses outside the cluster only (an IPv6 rule needs its own excepts)", to)
	}
	var except []netip.Prefix
	for _, c := range list(to, "ipBlock", "except") {
		p := netip.MustParsePrefix(c.(string))
		if !p.Addr().Is4() {
			t.Errorf("except %s is not IPv4", p)
		}
		except = append(except, p)
	}
	excluded := func(a netip.Addr) bool {
		for _, e := range except {
			if e.Contains(a) {
				return true
			}
		}
		return false
	}
	// What the proxy refuses to connect to, the cluster refuses too, and nothing else: every /24 of the IPv4 space is compared
	// (the smallest block of the table is a /24, and 192.0.0.0/24 is refused whole), so a block added to the code's table and
	// not here is found, and so is an except that cuts off public addresses.
	for n := uint64(0); n < 1<<32; n += 256 {
		a := netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), 0})
		if refused := !addr.Public(a); refused != excluded(a) {
			t.Fatalf("%s: the proxy refuses it: %v; the policy excludes it: %v", a, refused, excluded(a))
		}
	}
	for _, a := range []string{"0.0.0.0", "10.255.255.254", "100.127.255.254", "127.0.0.1", "169.254.169.254", "172.31.255.254", "192.0.0.9", "192.168.255.254", "239.255.255.250", "255.255.255.255"} {
		if a := netip.MustParseAddr(a); !excluded(a) || addr.Public(a) {
			t.Errorf("%s: excluded %v, public per the code %v", a, excluded(a), addr.Public(a))
		}
	}
	for _, a := range []string{"1.1.1.1", "93.184.216.34", "151.101.0.223", "192.31.196.1"} {
		if excluded(netip.MustParseAddr(a)) {
			t.Errorf("the public address %s is excluded", a)
		}
	}
	if p := ports(eg[0]); len(p) != 2 || p[0] != 80 || p[1] != 443 {
		t.Errorf("egress ports %v", p)
	}
}
