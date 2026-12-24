package session

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// CheckMounts says whether the list of the writable directories is true: that nothing else of the container can be written to. CheckEmpty looks at
// what is named, and a directory that nobody named could hold what a session before left (platform design 8b). mountinfo is the text of
// /proc/self/mountinfo (proc(5)). The root has to be read-only, and every mount that is not has to be named, or be one that Kubernetes or
// the runtime makes by itself, which there is no way to leave out:
//   - the file systems that are none: proc, sysfs with the cgroups, devpts, the message queues. And /dev itself, which belongs to root;
//   - the single files: /etc/hosts, /etc/hostname, /etc/resolv.conf, /dev/termination-log, the devices.
//
// /dev/shm is none of these: every user can write to it. A line that cannot be read counts as one that says no.
func CheckMounts(mountinfo string, dirs []string) error {
	root := false
	for line := range strings.Lines(mountinfo) {
		m, err := readMount(line)
		switch {
		case err != nil:
			return err
		case m.at == "/" && m.writable:
			return errors.New("the root of the container can be written to: it has to be read-only")
		case m.at == "/":
			root = true
		case m.writable && !m.made() && !slices.ContainsFunc(dirs, m.within):
			return fmt.Errorf("%s (%s) can be written to and is not among the directories that are named", m.at, m.kind)
		}
	}
	if !root {
		return errors.New("the root of the container is not in the list of its mounts")
	}
	return nil
}

// mount is one line: where it is, the file system, which part of that, and whether it can be written to.
type mount struct {
	at, kind, part string
	writable       bool
}

var octal = regexp.MustCompile(`\\[0-7]{3}`)

// readMount reads "36 35 98:0 /part /at rw,noatime master:1 - ext3 /dev/root rw,errors=continue": there may be several fields before the
// hyphen or none, and the source after the kind may be empty.
func readMount(line string) (mount, error) {
	bad := errors.New("a line of the container's mounts cannot be read")
	f := strings.Fields(line)
	if len(f) < 9 {
		return mount{}, bad
	}
	end := slices.Index(f[6:], "-") + 6
	if end < 6 || len(f) < end+3 {
		return mount{}, bad
	}
	at := octal.ReplaceAllStringFunc(f[4], func(s string) string {
		n, _ := strconv.ParseUint(s[1:], 8, 8)
		return string([]byte{byte(n)})
	})
	if !strings.HasPrefix(at, "/") {
		return mount{}, bad
	}
	readOnly := func(options string) bool { return slices.Contains(strings.Split(options, ","), "ro") }
	return mount{at: filepath.Clean(at), kind: f[end+1], part: f[3], writable: !readOnly(f[5]) && !readOnly(f[len(f)-1])}, nil
}

func (m mount) within(dir string) bool {
	dir = filepath.Clean(dir)
	return m.at == dir || strings.HasPrefix(m.at, dir+"/")
}

// files are what is mounted as a single file, by the kubelet and the runtimes.
var files = []string{"/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/dev/termination-log",
	"/dev/console", "/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom", "/dev/tty", "/dev/ptmx"}

// made: Kubernetes or the runtime has made it by itself. Where it is and what it is both count: a volume at one of these places is a volume.
func (m mount) made() bool {
	switch {
	case slices.Contains(files, m.at):
		return true
	case m.at == "/dev":
		return m.kind == "tmpfs" || m.kind == "devtmpfs" || m.kind == "dev" // the last is gVisor's word
	case m.within("/dev"):
		return m.kind == "devpts" || m.kind == "mqueue"
	case m.within("/proc"):
		return m.kind == "proc" || m.part == "/null" // a file of /proc that is masked: the device lies over it
	case m.within("/sys"):
		return m.kind == "sysfs" || m.kind == "cgroup" || m.kind == "cgroup2"
	}
	return false
}
