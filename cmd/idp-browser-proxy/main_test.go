package main

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary is the proxy when it is asked to be: what is tested is the start of the real main.
func TestMain(m *testing.M) {
	if os.Getenv("PROXY_TEST_BE_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestStartUpRefusesWrongSessionSettings(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	render := file("render.key", strings.Repeat("r", 32)+"\n")
	session := file("session.key", strings.Repeat("s", 32)+"\n")
	const keySetting, denySetting = "IDP_BROWSER_PROXY_SESSION_ADMIN_KEY_FILE", "IDP_BROWSER_PROXY_SESSION_DENY_HOSTS"
	for _, c := range []struct {
		name    string
		env     []string
		refusal string // "" when it must start
		says    string // of the line that says it listens
	}{
		{"no session key", nil, "", `"sessions":false`},
		{"a session key", []string{keySetting + "=" + session, denySetting + "=a.example, *.B.example"}, "", `"sessions":true`},
		{"the renderer's key again", []string{keySetting + "=" + file("same.key", strings.Repeat("r", 32))}, keySetting, ""},
		{"a short key", []string{keySetting + "=" + file("short.key", "short")}, keySetting, ""},
		{"an empty key file", []string{keySetting + "=" + file("empty.key", "\n")}, keySetting, ""},
		{"no such key file", []string{keySetting + "=" + filepath.Join(dir, "none")}, keySetting, ""},
		{"a deny list that is not hosts", []string{denySetting + "=a.example,https://b.example/"}, denySetting, ""},
	} {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append([]string{"PROXY_TEST_BE_MAIN=1", "IDP_BROWSER_PROXY_ADMIN_KEY_FILE=" + render,
			"IDP_BROWSER_PROXY_LISTEN=127.0.0.1:0", "IDP_BROWSER_PROXY_ADMIN_LISTEN=127.0.0.1:0", "IDP_BROWSER_PROXY_METRICS=127.0.0.1:0"}, c.env...)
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
		line, _ := bufio.NewReader(out).ReadString('\n') // the first line says that it listens; a refusal writes none
		if line != "" {
			cmd.Process.Kill()
		}
		err = cmd.Wait()
		kill.Stop()
		if c.refusal == "" {
			if !strings.Contains(line, "listening") || !strings.Contains(line, c.says) {
				t.Errorf("%s: it did not start: %q %s", c.name, line, stderr.String())
			}
			continue
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(stderr.String(), c.refusal) {
			t.Errorf("%s: %v, %q, stderr %q: want exit status 2 and the name of the setting", c.name, err, line, stderr.String())
		}
	}
}
