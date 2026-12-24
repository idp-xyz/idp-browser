// idp-browser-sessions: the session manager. It is the MCP server behind the platform's gateway through which an agent browses, and
// it drives the session pods (cmd/idp-browser-session) and their windows at the egress proxy (layer 2; ADR-0001 D27 to D39). It runs
// no browser. There is exactly one of it: its table of sessions, its quotas and the list of the pods it has used are in memory.
// Configuration is by environment; keys are read from files, never from the environment. A file that cannot be a key, by its size, is
// refused; who else may read it is not looked at, as in the other binaries: that is for whoever mounts it. (The manifests
// mount Secrets with Kubernetes' default mode, 0644: this is the only process of its pod.) A configuration error is written to stderr and the exit status is 2.
//
//	IDP_BROWSER_SESSIONS_LISTEN             address of the MCP endpoint, POST /mcp (default 127.0.0.1:8592); a non-loopback address
//	                                        needs IDP_BROWSER_PRIVATE_NETWORK=true (the operator's statement that only the gateway reaches it)
//	IDP_BROWSER_SESSIONS_METRICS            address of /healthz /readyz /metrics (default 127.0.0.1:9592); as the one above, a non-loopback
//	                                        address needs IDP_BROWSER_PRIVATE_NETWORK=true
//	IDP_BROWSER_SESSIONS_CALLER_KEYS_FILE   PEM public key(s) of the gateway's caller assertion (P-256). Required
//	IDP_BROWSER_SESSIONS_CALLER_AUDIENCE    the endpoint this service is registered under in the gateway, for example
//	                                        http://browser-sessions:8592/mcp. Required: there is no mode that believes an unsigned caller
//	IDP_BROWSER_SESSIONS_SIGNING_KEY_FILE   the PRIVATE key of the messages to the pods (PEM, PKCS#8, Ed25519); the pods have the public
//	                                        half (IDP_BROWSER_SESSION_MANAGER_KEY_FILE). Required
//
// Where the session pods are: exactly one of the two, a list or Kubernetes.
//
//	IDP_BROWSER_SESSIONS_PODS               the session pods, comma-separated host:port (a static list, for compose). A name that resolves
//	                                        to several addresses is as many pods
//	IDP_BROWSER_SESSIONS_KUBE_NAMESPACE     the namespace of the session pods. They are found and deleted through the cluster API, with the
//	                                        pod's service account (get, list and delete on pods, in that namespace); every pod that is
//	                                        there at the start is deleted
//	IDP_BROWSER_SESSIONS_KUBE_SELECTOR      which of its pods they are: label=value, or several with commas. Required with the namespace
//	IDP_BROWSER_SESSIONS_KUBE_PORT          the port of their messages (default 8591)
//	IDP_BROWSER_SESSIONS_KUBE_NOT_READY_S   how long a pod may be there without being ready before it is deleted (default 180, 30 to 3600):
//	                                        longer than a node needs to get the image
//
//	IDP_BROWSER_SESSIONS_PROXY              the egress proxy's host:port as the PODS reach it (3128). Required. On Kubernetes a name is looked
//	                                        up for every claim and the pod is told the address: the pods ask no name server
//	IDP_BROWSER_SESSIONS_PROXY_ADMIN        the proxy's admin URL as this process reaches it, http://host:3129. Required
//	IDP_BROWSER_SESSIONS_PROXY_ADMIN_KEY_FILE  the SESSION admin key (at least 32 bytes), which only this process has. Required
//	IDP_BROWSER_SESSIONS_TAG_KEY_FILE       the key of the hashes that stand for sessions, tenants and members in the logs (at least 32
//	                                        bytes). Required
//	IDP_BROWSER_SESSIONS_TENANTS_FILE       the tenants file (docs/RUNBOOK.md). Unset: no tenant may browse
//
//	IDP_BROWSER_SESSIONS_LIFE_S             the life of a session (default 3600, at most that)
//	IDP_BROWSER_SESSIONS_IDLE_S             how long one may be left alone (default 600, at most 3600)
//	IDP_BROWSER_SESSIONS_ACTIONS            page-visible actions that one confirmation covers (default 30, at most that)
//	IDP_BROWSER_SESSIONS_BITS               what they may tell the page together (default 240, at most that)
//	IDP_BROWSER_SESSIONS_CALLS              tool calls of one session (default 200)
//	IDP_BROWSER_SESSIONS_CALL_S             how long after its start a call may still begin something (default 50, which is also the least:
//	                                        what it takes at most to list the pods, ask them, look up the proxy, claim a pod and open an address, one after
//	                                        the other). The gateway and idp-host wait for 60
//	IDP_BROWSER_PORTS                       the ports an address may name (default 80,443; the list of the proxy and of the pods)
//	IDP_BROWSER_TEST_ORIGINS                for tests only, as in the other binaries
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"idp-browser/internal/envcfg"
	"idp-browser/internal/kube"
	"idp-browser/internal/manager"
	"idp-browser/internal/mcp"
	wire "idp-browser/internal/sessionwire"
)

var version = "dev"

// serviceAccount is where the token for the cluster API is. It is no setting: only a test has another one.
var serviceAccount = kube.ServiceAccount

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	var r envcfg.Reader
	const s = "IDP_BROWSER_SESSIONS_"
	listen := r.String(s+"LISTEN", "127.0.0.1:8592")
	metrics := r.String(s+"METRICS", "127.0.0.1:9592")
	private := r.Bool("IDP_BROWSER_PRIVATE_NETWORK", false)
	keys, audience := r.File(s+"CALLER_KEYS_FILE"), r.String(s+"CALLER_AUDIENCE", "")
	signing := r.File(s + "SIGNING_KEY_FILE")
	pods := r.List(s+"PODS", nil)
	namespace, selector := r.String(s+"KUBE_NAMESPACE", ""), r.String(s+"KUBE_SELECTOR", "")
	podPort, notReady := r.Int(s+"KUBE_PORT", 8591, 1, 65535), r.Int(s+"KUBE_NOT_READY_S", 180, 30, 3600)
	tenantsFile := r.String(s+"TENANTS_FILE", "")
	d := manager.DefaultLimits
	cfg := manager.Config{
		Log:           log,
		Proxy:         r.String(s+"PROXY", ""),
		ProxyAdmin:    r.String(s+"PROXY_ADMIN", ""),
		ProxyAdminKey: r.File(s + "PROXY_ADMIN_KEY_FILE"),
		TagKey:        r.File(s + "TAG_KEY_FILE"),
		Limits: manager.Limits{
			Life:    time.Duration(r.Int(s+"LIFE_S", int(d.Life/time.Second), 60, int(d.Life/time.Second))) * time.Second,
			Idle:    time.Duration(r.Int(s+"IDLE_S", int(d.Idle/time.Second), 10, 3600)) * time.Second,
			Actions: r.Int(s+"ACTIONS", d.Actions, 1, d.Actions),
			Bits:    r.Int(s+"BITS", d.Bits, 1, d.Bits),
			Calls:   r.Int(s+"CALLS", d.Calls, 1, 100_000),
		},
		CallTime:    time.Duration(r.Int(s+"CALL_S", 50, int(manager.MinCallTime/time.Second), 600)) * time.Second,
		Ports:       r.Ports("IDP_BROWSER_PORTS", nil),
		TestOrigins: r.Origins("IDP_BROWSER_TEST_ORIGINS"),
	}
	if r.Err != nil {
		die("%v", r.Err)
	}
	for name, l := range map[string]string{"LISTEN": listen, "METRICS": metrics} {
		if !envcfg.Loopback(l) && !private {
			die(s+"%s %s is not a loopback address: set IDP_BROWSER_PRIVATE_NETWORK=true to say that the NetworkPolicy limits who reaches it (the gateway; the monitoring)", name, l)
		}
	}
	const pemMost, secretLeast, secretMost = 64 << 10, 32, 4 << 10
	for name, b := range map[string][]byte{"CALLER_KEYS_FILE": keys, "SIGNING_KEY_FILE": signing} {
		if len(b) > pemMost {
			die(s+"%s has %d bytes: that is no file of PEM keys", name, len(b))
		}
	}
	for name, b := range map[string][]byte{"PROXY_ADMIN_KEY_FILE": cfg.ProxyAdminKey, "TAG_KEY_FILE": cfg.TagKey} {
		if len(b) < secretLeast || len(b) > secretMost {
			die(s+"%s is required and must hold %d to %d bytes, not %d (openssl rand -hex 32; the first of the two is the key the proxy has for sessions)", name, secretLeast, secretMost, len(b))
		}
	}
	if len(keys) == 0 || audience == "" {
		die(s + "CALLER_KEYS_FILE and " + s + "CALLER_AUDIENCE are required: the tools are for the members the gateway signs for")
	}
	callers, err := mcp.NewCallerVerifier(keys, audience)
	if err != nil {
		die(s+"CALLER_KEYS_FILE: %v", err)
	}
	if cfg.Signer, err = wire.NewSigner(signing); err != nil {
		die(s+"SIGNING_KEY_FILE is required, one PEM private key (Ed25519): %v", err)
	}
	if (len(pods) == 0) == (namespace == "") {
		die(s + "PODS (host:port of the session pods) or " + s + "KUBE_NAMESPACE (where they are on Kubernetes) is required, and not both")
	}
	for _, name := range []string{"KUBE_SELECTOR", "KUBE_PORT", "KUBE_NOT_READY_S"} {
		if namespace == "" && os.Getenv(s+name) != "" {
			die(s + name + " is about pods on Kubernetes: there is no " + s + "KUBE_NAMESPACE")
		}
	}
	for _, p := range pods {
		if host, port, err := net.SplitHostPort(p); err != nil || host == "" || port == "" {
			die(s+"PODS: %q is not host:port", p)
		}
	}
	cfg.Pods = &manager.Static{Addrs: pods}
	where := any(len(pods)) // for the log
	if namespace != "" {
		api, err := kube.New(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"), serviceAccount, namespace, selector)
		if err != nil {
			die(s+"KUBE_NAMESPACE, _KUBE_SELECTOR: %v", err)
		}
		cfg.Pods = &manager.Cluster{API: api, Port: podPort, NotReady: time.Duration(notReady) * time.Second}
		where = "namespace " + namespace
	}
	if tenantsFile == "" {
		log.Warn("no tenants file (" + s + "TENANTS_FILE): no tenant may browse")
	} else if cfg.Tenants, err = manager.LoadTenants(tenantsFile); err != nil {
		die(s+"TENANTS_FILE: %v", err)
	}
	if len(cfg.TestOrigins) > 0 {
		log.Warn("TEST ORIGINS are set: the address rules do not apply to them. Never in production.", "origins", len(cfg.TestOrigins))
	}
	m, err := manager.New(cfg)
	if err != nil {
		die("%v", err)
	}
	endpoint, err := m.Handler(callers, version)
	if err != nil {
		die("%v", err)
	}

	api := http.NewServeMux()
	api.Handle("/mcp", endpoint)
	// what a call has begun in its time it finishes: an action, the window, the end of a session that failed
	srv := &http.Server{Addr: listen, Handler: api, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: cfg.CallTime + time.Minute, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	ops := http.NewServeMux()
	ops.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	ops.HandleFunc("/readyz", func(w http.ResponseWriter, q *http.Request) {
		if err := m.Ready(q.Context()); err != nil {
			http.Error(w, "not ready: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ready")
	})
	ops.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) { m.WriteMetrics(w) })
	opsSrv := &http.Server{Addr: metrics, Handler: ops, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go m.Run(ctx)
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	go func() { errc <- opsSrv.ListenAndServe() }()
	log.Info("idp-browser-sessions listening", "version", version, "addr", listen, "ops", metrics, "pods", where, "tenants", cfg.Tenants.Enabled(), "keys", callers.KeyIDs())
	status := 0
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
			status = 1
		}
	}
	// the calls under way have their time, then every session ends: the pods are told, or they would wait for this process in vain
	late, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(late)
	m.Close()
	_ = opsSrv.Shutdown(late)
	os.Exit(status)
}
