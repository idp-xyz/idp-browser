// idp-browser-session: a session pod. One process holds one Chromium for one browsing session, does what the session manager
// tells it, and exits when the session has ended (layer 2; ADR-0001 D20 to D26, the README has the messages). It is in the
// renderer's image, next to idp-browser. A configuration error is written to stderr and the exit status is 2; the status is 0
// when a session has ended, whatever the reason, and 1 when the pod could not become fresh.
//
//	IDP_BROWSER_SESSION_LISTEN           address of the messages (default 127.0.0.1:8591); a non-loopback address needs
//	                                     IDP_BROWSER_PRIVATE_NETWORK=true (the operator's statement that only the manager reaches it)
//	IDP_BROWSER_SESSION_MANAGER_KEY_FILE the manager's PUBLIC key: one PEM block, Ed25519. Required
//	IDP_BROWSER_SESSION_WRITABLE_DIRS    every directory of the container that can be written to, comma-separated, for example
//	                                     /profile,/tmp,/dev/shm. Required: the pod does not start when one of them is not there or
//	                                     not empty. The profile directory has to be one of them: it gets a file "claimed" with the
//	                                     claim, which stays, so that a pod that has had its session does not start again on it.
//	                                     The list has to be the whole truth: the root is read-only and nothing else can be written to, by
//	                                     /proc/self/mountinfo, or the pod does not start (internal/session/mounts.go)
//	POD_UID                              the identity the messages are bound to: the UID of the Kubernetes pod (downward API).
//	                                     Empty: a random one, made at the start
//	IDP_BROWSER_SESSION_MEMORY_MB        the most the browser may grow over what it had when it was claimed (default 1536); above it
//	                                     the session ends
//	IDP_BROWSER_SETTLE_MS                the longest wait for a loaded page to go quiet (default 5000)
//	IDP_BROWSER_CHROME, IDP_BROWSER_PROFILE_DIR, IDP_BROWSER_NO_SANDBOX, IDP_BROWSER_ISOLATED_BY, IDP_BROWSER_PORTS,
//	IDP_BROWSER_TEST_ORIGINS             as for idp-browser
//	IDP_BROWSER_TEST_TRUST_SPKI          for tests only: the SHA-256 of public keys, in base64, comma-separated. Chromium takes a
//	                                     certificate with one of them whoever has signed it. The fetch of robots.txt goes by
//	                                     SSL_CERT_FILE instead, which then takes the place of all public roots
//
// The address of the egress proxy, the session's credential there and the limits come with the claim.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"idp-browser/internal/envcfg"
	"idp-browser/internal/session"
	wire "idp-browser/internal/sessionwire"

	// The image holds no CA certificates (Chromium brings its own). This import registers Mozilla's roots as the fallback of
	// crypto/x509, which Go uses when the system has none: for robots.txt, which this process fetches itself (ADR-0001 D25, as idp-web).
	_ "golang.org/x/crypto/x509roots/fallback"
)

var version = "dev"

func die(status int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(status)
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	var r envcfg.Reader
	listen := r.String("IDP_BROWSER_SESSION_LISTEN", "127.0.0.1:8591")
	private := r.Bool("IDP_BROWSER_PRIVATE_NETWORK", false)
	keyPEM := r.File("IDP_BROWSER_SESSION_MANAGER_KEY_FILE")
	dirs := r.String("IDP_BROWSER_SESSION_WRITABLE_DIRS", "")
	cfg := session.Config{
		PodID:         r.String("POD_UID", ""),
		ChromePath:    r.String("IDP_BROWSER_CHROME", "/headless-shell/headless-shell"),
		ProfileDir:    r.String("IDP_BROWSER_PROFILE_DIR", "/profile"),
		NoSandbox:     r.Bool("IDP_BROWSER_NO_SANDBOX", false),
		IsolatedBy:    r.String("IDP_BROWSER_ISOLATED_BY", ""),
		MemoryMB:      r.Int("IDP_BROWSER_SESSION_MEMORY_MB", 1536, 64, 1<<20),
		Settle:        time.Duration(r.Int("IDP_BROWSER_SETTLE_MS", 5000, 100, 30000)) * time.Millisecond,
		Ports:         r.Ports("IDP_BROWSER_PORTS", nil),
		TestOrigins:   r.Origins("IDP_BROWSER_TEST_ORIGINS"),
		TestTrustSPKI: r.KeyHashes("IDP_BROWSER_TEST_TRUST_SPKI"),
		Log:           log,
	}
	if r.Err != nil {
		die(2, "%v", r.Err)
	}
	if !envcfg.Loopback(listen) && !private {
		die(2, "IDP_BROWSER_SESSION_LISTEN %s is not a loopback address: set IDP_BROWSER_PRIVATE_NETWORK=true to say that only the session manager can reach it (the NetworkPolicy)", listen)
	}
	if len(keyPEM) == 0 {
		die(2, "IDP_BROWSER_SESSION_MANAGER_KEY_FILE is required: the pod does only what the session manager has signed")
	}
	var err error
	if cfg.Key, err = wire.ParsePublicKey(keyPEM); err != nil {
		die(2, "IDP_BROWSER_SESSION_MANAGER_KEY_FILE: %v", err)
	}
	if dirs == "" {
		die(2, "IDP_BROWSER_SESSION_WRITABLE_DIRS is required: name every directory of the container that can be written to, for example /profile,/tmp,/dev/shm; the pod starts only when they are empty")
	}
	covered := false
	for _, d := range strings.Split(dirs, ",") {
		cfg.WritableDirs = append(cfg.WritableDirs, strings.TrimSpace(d))
	}
	for _, d := range cfg.WritableDirs {
		covered = covered || filepath.Clean(d) == filepath.Clean(cfg.ProfileDir)
	}
	if !covered {
		die(2, "IDP_BROWSER_SESSION_WRITABLE_DIRS does not have the profile directory %s", cfg.ProfileDir)
	}
	if cfg.PodID == "" {
		cfg.PodID = "boot-" + rand.Text()
	}
	if len(cfg.TestOrigins) > 0 {
		log.Warn("TEST ORIGINS are set: the address rules do not apply to them. Never in production.", "origins", len(cfg.TestOrigins))
	}
	if len(cfg.TestTrustSPKI) > 0 {
		log.Warn("TEST KEYS are trusted: whoever has one of them can be any https website for the browser. Never in production.", "keys", len(cfg.TestTrustSPKI))
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err == nil {
		err = session.CheckMounts(string(mounts), cfg.WritableDirs)
	}
	if err != nil {
		die(1, "the pod is not clean and will not take a session: %v. IDP_BROWSER_SESSION_WRITABLE_DIRS has to name every directory that can be written to", err)
	}
	pod, err := session.Start(cfg)
	if err != nil {
		die(1, "%v", err)
	}
	srv := &http.Server{Addr: listen, Handler: pod, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("a session pod is fresh", "version", version, "addr", listen, "pod", cfg.PodID, "noSandbox", cfg.NoSandbox)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	status := 0
	select {
	case <-pod.Done():
	case <-sig:
		pod.End(wire.EndStop)
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("cannot listen", "err", err)
			status = 1
		}
		pod.End(wire.EndStop)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // the last answer goes out
	defer cancel()
	_ = srv.Shutdown(ctx)
	os.Exit(status)
}
