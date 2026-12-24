package render

// What a browsing session shares with a render (internal/session, ADR-0001 D20): the command line of Chromium, the
// permissions that are denied, and the memory of a process tree. A session keeps one browser for its whole life and drives it
// itself; it does not use the pool.

import (
	"fmt"
	"strings"
)

// CommandLine is chromeFlags as arguments, with more features switched off, and Env the browser's whole environment.
func (c *Config) CommandLine(dir string, disable ...string) []string {
	var args []string
	for _, f := range c.chromeFlags(dir) {
		switch v := f.value.(type) {
		case bool:
			if v {
				args = append(args, "--"+f.name)
			}
		default:
			s := fmt.Sprint(v)
			if f.name == "disable-features" && len(disable) > 0 {
				s += "," + strings.Join(disable, ",")
			}
			args = append(args, "--"+f.name+"="+s)
		}
	}
	return args
}

// ChromeEnv is the environment of a browser whose profile is dir: nothing of this process's own.
func ChromeEnv(dir string) []string {
	return []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir + "/config", "XDG_CACHE_HOME=" + dir + "/cache", "TMPDIR=" + dir + "/tmp", "LANG=en_US.UTF-8", "PATH=/headless-shell:/usr/bin"}
}

// DeniedPermissions are the permissions a browser context is told to deny.
func DeniedPermissions() []string { return append([]string(nil), deniedPermissions...) }

// TreeMemory is the memory of a process and everything below it, in bytes (mem.go: judge it by growth only).
func TreeMemory(pid int) int64 { return systemMeter().tree(pid) }

// KillTree kills a process and everything below it.
func KillTree(pid int) { killTree(pid) }
