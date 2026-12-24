package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"idp-browser/internal/kube/kubetest"
)

// The test binary is the manager when it is asked to be: what is tested is the start of the real main.
func TestMain(m *testing.M) {
	if os.Getenv("SESSIONS_TEST_BE_MAIN") == "1" {
		if dir := os.Getenv("SESSIONS_TEST_ACCOUNT"); dir != "" {
			serviceAccount = dir
		}
		main()
		return
	}
	os.Exit(m.Run())
}

const prefix = "IDP_BROWSER_SESSIONS_"

// settings are enough for a start, on ports nobody has.
func settings(t *testing.T) (map[string]string, func(name, content string) string) {
	t.Helper()
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	block := func(kind string, der []byte, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	gateway, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	pub, err := x509.MarshalPKIXPublicKey(&gateway.PublicKey)
	_, own, _ := ed25519.GenerateKey(rand.Reader)
	priv, err2 := x509.MarshalPKCS8PrivateKey(own)
	free := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	return map[string]string{
		"LISTEN": free(), "METRICS": free(),
		"CALLER_KEYS_FILE": file("gateway.pub", block("PUBLIC KEY", pub, err)), "CALLER_AUDIENCE": "http://browser-sessions:8592/mcp",
		"SIGNING_KEY_FILE": file("manager.key", block("PRIVATE KEY", priv, err2)), "PODS": "127.0.0.1:1", "PROXY": "proxy:3128", "PROXY_ADMIN": "http://127.0.0.1:1",
		"PROXY_ADMIN_KEY_FILE": file("admin.key", strings.Repeat("a", 32)), "TAG_KEY_FILE": file("tag.key", strings.Repeat("t", 32)),
		"TENANTS_FILE": file("tenants.yaml", "tenants: {acme: {enabled: true}}\n"),
	}, file
}

func command(set map[string]string, more ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append([]string{"SESSIONS_TEST_BE_MAIN=1"}, more...)
	for k, v := range set {
		if v != "" {
			cmd.Env = append(cmd.Env, prefix+k+"="+v)
		}
	}
	return cmd
}

func TestTheManagerStartsAndStops(t *testing.T) {
	set, _ := settings(t)
	set["CALL_S"] = "50" // the least there is
	cmd := command(set)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
	defer kill.Stop()
	line, _ := bufio.NewReader(out).ReadString('\n')
	if !strings.Contains(line, "listening") || !strings.Contains(line, `"tenants":1`) {
		cmd.Process.Kill()
		t.Fatalf("%q %s", line, stderr.String())
	}
	get := func(url string) (int, string) {
		for range 50 {
			resp, err := http.Get(url)
			if err == nil {
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(b)
			}
			time.Sleep(20 * time.Millisecond)
		}
		return 0, ""
	}
	if code, _ := get("http://" + set["METRICS"] + "/healthz"); code != 200 {
		t.Errorf("healthz %d", code)
	}
	if code, body := get("http://" + set["METRICS"] + "/readyz"); code != 503 { // there is no proxy
		t.Errorf("readyz %d %s", code, body)
	}
	if code, body := get("http://" + set["METRICS"] + "/metrics"); code != 200 || !strings.Contains(body, "idp_browser_sessions_live 0\n") {
		t.Errorf("metrics %d %s", code, body)
	}
	if code, _ := get("http://" + set["LISTEN"] + "/mcp"); code != http.StatusMethodNotAllowed {
		t.Errorf("GET /mcp %d", code)
	}
	if code, _ := get("http://" + set["LISTEN"] + "/metrics"); code != 404 {
		t.Errorf("the gateway's port has metrics: %d", code)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Errorf("%v %s", err, stderr.String())
	}
}

func TestTheManagerDoesNotStartOnWrongSettings(t *testing.T) {
	good, file := settings(t)
	short, tenants := file("short", "x"), file("wrong.yaml", "tenants: {acme: {enabled: true, denyHost: [a.example]}}")
	long := file("long", strings.Repeat("k", 1<<20))
	padded := func(setting string) string {
		b, err := os.ReadFile(good[setting])
		if err != nil {
			t.Fatal(err)
		}
		return file("padded-"+setting, string(b)+strings.Repeat("\n# more", 20_000))
	}
	says := map[string]string{"pods in a list and on Kubernetes": "not both"} // outside a cluster the second alone is refused too
	for _, c := range []struct{ name, setting, value string }{
		{"no gateway key", "CALLER_KEYS_FILE", ""}, {"no audience", "CALLER_AUDIENCE", ""}, {"a gateway key that is none", "CALLER_KEYS_FILE", short},
		{"no signing key", "SIGNING_KEY_FILE", ""}, {"the wrong kind of signing key", "SIGNING_KEY_FILE", good["CALLER_KEYS_FILE"]},
		{"no pods", "PODS", ""}, {"a pod without a port", "PODS", "browser-session"},
		{"pods in a list and on Kubernetes", "KUBE_NAMESPACE", "idp-browser-sessions"}, {"a selector and no Kubernetes", "KUBE_SELECTOR", "a=b"},
		{"a port and no Kubernetes", "KUBE_PORT", "8591"}, {"a time and no Kubernetes", "KUBE_NOT_READY_S", "60"},
		{"no proxy", "PROXY", ""}, {"no admin", "PROXY_ADMIN", ""}, {"an admin without a scheme", "PROXY_ADMIN", "proxy:3129"},
		{"no admin key", "PROXY_ADMIN_KEY_FILE", ""}, {"a short admin key", "PROXY_ADMIN_KEY_FILE", short},
		{"no tag key", "TAG_KEY_FILE", ""}, {"a short tag key", "TAG_KEY_FILE", short},
		{"a tenants file with a misspelt key", "TENANTS_FILE", tenants}, {"no such tenants file", "TENANTS_FILE", tenants + ".none"},
		{"more actions than the design has", "ACTIONS", "31"}, {"more bits", "BITS", "241"}, {"a longer life", "LIFE_S", "3601"},
		{"an address for everybody", "LISTEN", "0.0.0.0:0"}, {"metrics for everybody", "METRICS", "0.0.0.0:0"}, {"metrics on every address", "METRICS", ":0"},
		{"an admin key that is a whole file", "PROXY_ADMIN_KEY_FILE", long}, {"a tag key that is a whole file", "TAG_KEY_FILE", long},
		{"a signing key in a very long file", "SIGNING_KEY_FILE", padded("SIGNING_KEY_FILE")}, {"a gateway key in a very long file", "CALLER_KEYS_FILE", padded("CALLER_KEYS_FILE")},
		{"calls too short to open anything", "CALL_S", "45"}, {"by a second", "CALL_S", "49"},
	} {
		set := map[string]string{}
		for k, v := range good {
			set[k] = v
		}
		set[c.setting] = c.value
		cmd := command(set)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		kill := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
		if line, _ := bufio.NewReader(out).ReadString('\n'); line != "" { // it has started; a refusal writes nothing here
			cmd.Process.Kill()
		}
		err = cmd.Wait()
		kill.Stop()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || stderr.Len() == 0 || !strings.Contains(stderr.String(), says[c.name]) {
			t.Errorf("%s: %v, stderr %q: want exit status 2 and a reason", c.name, err, stderr.String())
		}
	}
}

// On Kubernetes: the pods that are there at the start are deleted through the API, with the service account, and only then is the
// process ready.
func TestTheManagerFindsItsPodsOnKubernetes(t *testing.T) {
	set, _ := settings(t)
	api := kubetest.New(t, kubetest.Pod{Name: "of-before", UID: "uid-0001", IP: "10.1.0.1"}, kubetest.Pod{Name: "crashing", UID: "uid-0002", NotReady: true})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer proxy.Close()
	set["PODS"], set["PROXY_ADMIN"] = "", proxy.URL
	set["KUBE_NAMESPACE"], set["KUBE_SELECTOR"] = kubetest.Namespace, kubetest.Selector
	api.Do(func() {
		api.Instead = func(w http.ResponseWriter, call string) bool {
			if strings.HasPrefix(call, "delete crashing") {
				kubetest.Refuse(w, 503, "ServiceUnavailable")
				return true
			}
			return false
		}
	})
	cluster := []string{"KUBERNETES_SERVICE_HOST=" + api.Host(), "KUBERNETES_SERVICE_PORT=" + api.Port(), "SESSIONS_TEST_ACCOUNT=" + api.Dir}
	cmd := command(set, cluster...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer time.AfterFunc(30*time.Second, func() { cmd.Process.Kill() }).Stop()
	ready := func() (int, string) {
		resp, err := http.Get("http://" + set["METRICS"] + "/readyz")
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; !ok(); i++ {
			if i == 200 {
				cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("%s: not in time\n%s", what, out.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	until("the first list", func() bool { return slices.Equal(api.Names(), []string{"crashing"}) })
	var code int
	var body string
	until("an answer", func() bool { code, body = ready(); return code != 0 }) // the pods are tidied beside the start of the ports
	if code != 503 || !strings.HasPrefix(body, "not ready: the ") {
		t.Errorf("while one of before is there: %d %s", code, body)
	}
	api.Do(func() { api.Instead = nil })
	until("ready", func() bool { code, _ := ready(); return code == 200 })
	if names := api.Names(); len(names) != 0 {
		t.Errorf("left: %v", names)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Errorf("%v %s", err, out.String())
	}
	api.Check()
	if strings.Contains(out.String(), "token-1") {
		t.Error("the token is in the log")
	}

	for name, c := range map[string]struct {
		change  map[string]string
		cluster []string
	}{
		"not in a cluster":            {nil, nil},
		"without a service account":   {nil, append(slices.Clone(cluster[:2]), "SESSIONS_TEST_ACCOUNT="+t.TempDir())},
		"without a selector":          {map[string]string{"KUBE_SELECTOR": ""}, cluster},
		"a namespace that is none":    {map[string]string{"KUBE_NAMESPACE": "a/b"}, cluster},
		"a time that is too short":    {map[string]string{"KUBE_NOT_READY_S": "5"}, cluster},
		"a port that is none":         {map[string]string{"KUBE_PORT": "0"}, cluster},
		"a selector of all but these": {map[string]string{"KUBE_SELECTOR": "a!=b"}, cluster},
	} {
		wrong := map[string]string{}
		for k, v := range set {
			wrong[k] = v
		}
		for k, v := range c.change {
			wrong[k] = v
		}
		cmd := command(wrong, c.cluster...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		late := time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
		err := cmd.Run()
		late.Stop()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || stderr.Len() == 0 {
			t.Errorf("%s: %v, stderr %q: want exit status 2 and a reason", name, err, stderr.String())
		}
	}
}
