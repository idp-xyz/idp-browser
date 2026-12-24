package session

import (
	"strings"
	"testing"
)

// Docker as `make test-browser` runs the image: --read-only, a tmpfs for /profile and /tmp, the tests mounted read-only at /t. Read in that
// container on 2026-12-24; some paths are shortened.
const inDocker = `6249 517 0:155 / / ro,relatime - overlay overlay rw,lowerdir=/var/lib/containerd/snapshots/215398/fs:/var/lib/containerd/snapshots/215387/fs,upperdir=/var/lib/containerd/snapshots/215399/fs,workdir=/var/lib/containerd/snapshots/215399/work
6251 6249 0:1250 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw
6252 6249 0:1306 / /dev rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
6253 6252 0:1311 / /dev/pts rw,nosuid,noexec,relatime - devpts devpts rw,gid=5,mode=620,ptmxmode=666
6254 6249 0:1320 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro
6255 6254 0:25 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw,nsdelegate
6256 6252 0:1248 / /dev/mqueue rw,nosuid,nodev,noexec,relatime - mqueue mqueue rw
6257 6252 0:1330 / /dev/shm rw,nosuid,nodev,noexec,relatime - tmpfs shm rw,size=65536k
6258 6249 0:1348 / /profile rw,nosuid,nodev,noexec,relatime - tmpfs tmpfs rw,size=3145728k,mode=755,uid=10600,gid=10600
6259 6249 8:48 /src/build/test /t ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
6260 6249 0:1349 / /tmp rw,nosuid,nodev,relatime - tmpfs tmpfs rw,size=524288k
6261 6249 8:48 /var/lib/docker/containers/b2138d/hostname /etc/hostname ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
6262 6249 8:48 /var/lib/docker/containers/b2138d/hosts /etc/hosts ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
6263 6249 8:48 /var/lib/docker/containers/b2138d/resolv.conf /etc/resolv.conf ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
2571 6251 0:1250 /bus /proc/bus ro,nosuid,nodev,noexec,relatime - proc proc rw
2572 6251 0:1250 /fs /proc/fs ro,nosuid,nodev,noexec,relatime - proc proc rw
2649 6251 0:1250 /irq /proc/irq ro,nosuid,nodev,noexec,relatime - proc proc rw
2650 6251 0:1250 /sys /proc/sys ro,nosuid,nodev,noexec,relatime - proc proc rw
3033 6251 0:1250 /sysrq-trigger /proc/sysrq-trigger ro,nosuid,nodev,noexec,relatime - proc proc rw
3077 6251 0:1350 / /proc/acpi ro,relatime - tmpfs tmpfs ro,size=4k,nr_inodes=1
3081 6251 0:1306 /null /proc/interrupts rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
3082 6251 0:1306 /null /proc/kcore rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
3083 6251 0:1306 /null /proc/keys rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
3084 6251 0:1350 / /proc/scsi ro,relatime - tmpfs tmpfs ro,size=4k,nr_inodes=1
3085 6251 0:1306 /null /proc/timer_list rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
3086 6254 0:1350 / /sys/firmware ro,relatime - tmpfs tmpfs ro,size=4k,nr_inodes=1
`

// Kubernetes with containerd and runc: the volumes of the session pods (deploy/kubernetes/session-pods.yaml), and what the kubelet and the
// runtime mount. Written after the one above and how the two are known to mount; not read in a pod yet.
const inKubernetes = `2210 2100 0:210 / / ro,relatime master:512 - overlay overlay rw,lowerdir=/var/lib/containerd/a/fs,upperdir=/var/lib/containerd/b/fs,workdir=/var/lib/containerd/b/work
2211 2210 0:212 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw
2212 2210 0:213 / /dev rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755,inode64
2213 2212 0:214 / /dev/pts rw,nosuid,noexec,relatime - devpts devpts rw,gid=5,mode=620,ptmxmode=666
2214 2212 0:205 / /dev/mqueue rw,nosuid,nodev,noexec,relatime - mqueue mqueue rw
2215 2210 0:209 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro
2216 2215 0:27 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw
2217 2210 8:48 /var/lib/kubelet/pods/u/volumes/kubernetes.io~empty-dir/profile /profile rw,relatime - ext4 /dev/sdd rw,discard
2218 2210 0:201 / /tmp rw,relatime - tmpfs tmpfs rw,size=262144k,inode64
2219 2212 0:202 / /dev/shm rw,relatime - tmpfs tmpfs rw,size=65536k,inode64
2220 2210 8:48 /var/lib/kubelet/pods/u/volumes/kubernetes.io~configmap/manager-key /etc/idp/manager ro,relatime - ext4 /dev/sdd rw,discard
2221 2210 8:48 /var/lib/kubelet/pods/u/etc-hosts /etc/hosts rw,relatime - ext4 /dev/sdd rw,discard
2222 2212 8:48 /var/lib/kubelet/pods/u/containers/session/7f /dev/termination-log rw,relatime - ext4 /dev/sdd rw,discard
2223 2210 8:48 /var/lib/containerd/s/hostname /etc/hostname ro,relatime - ext4 /dev/sdd rw,discard
2224 2210 8:48 /var/lib/containerd/s/resolv.conf /etc/resolv.conf ro,relatime - ext4 /dev/sdd rw,discard
2101 2211 0:212 /bus /proc/bus ro,nosuid,nodev,noexec,relatime - proc proc rw
2102 2211 0:213 /null /proc/kcore rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755,inode64
`

// gVisor: what a process reads there under runsc release-20260126.0 (the version of the kind cluster, platform kvm), in an OCI bundle with
// containerd's default mounts and the volumes of the session pods. Read on 2026-12-24; not yet in a pod. gVisor calls its /dev "dev", mounts
// /dev/shm and /tmp as volumes where a bundle has them, and shows version 1 of the cgroups in a tmpfs that is read-only.
const inGVisor = `16 15 0:17 / / ro - 9p none ro,trans=fd,rfdno=3,wfdno=3,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=fscache,disable_fifo_open,overlayfs_stale_read,directfs
18 16 0:18 / /dev rw,nosuid - dev none rw,mode=0755
19 16 0:19 / /sys ro,noexec,nosuid - sysfs none ro,dentry_cache_limit=1000
20 16 0:20 / /tmp rw - 9p none rw,trans=fd,rfdno=5,wfdno=5,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
21 16 0:21 / /proc rw,noexec,nosuid - proc none rw,dentry_cache_limit=1000
22 18 0:22 / /dev/shm rw - 9p none rw,trans=fd,rfdno=6,wfdno=6,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
23 18 0:23 / /dev/pts rw,noexec,nosuid - devpts none rw
24 16 0:24 / /profile rw - 9p none rw,trans=fd,rfdno=4,wfdno=4,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
25 16 0:25 / /etc/hosts rw - 9p none rw,trans=fd,rfdno=8,wfdno=8,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
26 16 0:26 / /etc/hostname ro - 9p none ro,trans=fd,rfdno=10,wfdno=10,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
27 19 0:27 / /sys/fs/cgroup ro,noexec,nosuid - tmpfs none ro
28 27 0:9 /t1 /sys/fs/cgroup/cpu rw - cgroup none rw,cpu
29 27 0:10 /t1 /sys/fs/cgroup/cpuacct rw - cgroup none rw,cpuacct
30 27 0:11 /t1 /sys/fs/cgroup/cpuset rw - cgroup none rw,cpuset
31 27 0:12 /t1 /sys/fs/cgroup/devices rw - cgroup none rw,devices
32 27 0:13 /t1 /sys/fs/cgroup/job rw - cgroup none rw,job
33 27 0:14 /t1 /sys/fs/cgroup/memory rw - cgroup none rw,memory
34 27 0:15 /t1 /sys/fs/cgroup/pids rw - cgroup none rw,pids
35 16 0:28 / /etc/idp/manager ro - 9p none ro,trans=fd,rfdno=7,wfdno=7,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
36 16 0:29 / /etc/resolv.conf ro - 9p none ro,trans=fd,rfdno=11,wfdno=11,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
37 18 0:30 / /dev/termination-log rw - 9p none rw,trans=fd,rfdno=9,wfdno=9,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
`

var named = []string{"/profile", "/tmp", "/dev/shm"}

func TestAPodWhoseWritableDirectoriesAreAllNamedMayStart(t *testing.T) {
	for name, info := range map[string]string{"docker": inDocker, "kubernetes": inKubernetes, "gvisor": inGVisor} {
		if err := CheckMounts(info, named); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := CheckMounts(info, []string{"/tmp/", "/dev/../dev/shm", "/profile"}); err != nil {
			t.Errorf("%s, written otherwise: %v", name, err)
		}
		for i, d := range named { // each of them has to be named
			err := CheckMounts(info, append(append([]string{}, named[:i]...), named[i+1:]...))
			if err == nil || !strings.Contains(err.Error(), d) {
				t.Errorf("%s: %s is not named: %v", name, d, err)
			}
		}
	}
}

func TestAPodThatCanWriteElsewhereDoesNotStart(t *testing.T) {
	line := func(at, options, kind, super string) string {
		return inKubernetes + "2300 2210 8:48 /x " + at + " " + options + " shared:7 - " + kind + " none " + super + "\n"
	}
	for name, c := range map[string]struct{ info, says string }{
		"a root that can be written to": {strings.Replace(inKubernetes, "/ / ro,relatime", "/ / rw,relatime", 1), "root"},
		"no root in it":                 {inKubernetes[strings.Index(inKubernetes, "\n")+1:], "root"},
		"nothing in it":                 {"", "root"},
		"a volume nobody named":         {line("/cache", "rw,relatime", "ext4", "rw"), "/cache"},
		"a tmpfs nobody named":          {line("/run", "rw,nosuid,nodev", "tmpfs", "rw"), "/run"},
		"a name that begins like one":   {line("/tmp2", "rw", "tmpfs", "rw"), "/tmp2"},
		"the home of one":               {line("/profiles/x", "rw", "tmpfs", "rw"), "/profiles/x"},
		"a name with a space":           {line(`/my\040cache`, "rw", "ext4", "rw"), "/my cache"},
		"all of /etc":                   {line("/etc", "rw", "ext4", "rw"), "/etc"},
		"below /etc/hosts":              {line("/etc/hosts/x", "rw", "ext4", "rw"), "/etc/hosts/x"},
		"a volume in /dev":              {line("/dev/data", "rw", "ext4", "rw"), "/dev/data"},
		"a disk as /dev":                {line("/dev", "rw", "ext4", "rw"), "/dev"},
		"gVisor's /dev elsewhere":       {line("/cache", "rw", "dev", "rw"), "/cache"},
		"gVisor's /dev in /dev":         {line("/dev/data", "rw", "dev", "rw"), "/dev/data"},
		"a volume in /proc":             {line("/proc/data", "rw", "tmpfs", "rw"), "/proc/data"},
		"a volume in /sys":              {line("/sys/data", "rw", "ext4", "rw"), "/sys/data"},
		"a cgroup elsewhere":            {line("/cg", "rw", "cgroup2", "rw"), "/cg"},
		"neither ro nor rw":             {line("/odd", "relatime", "ext4", "sync"), "/odd"},
		"a line cut off":                {inKubernetes + "2300 2210 8:48 / /cache rw", "cannot be read"},
		"a line without its end":        {inKubernetes + "2300 2210 8:48 / /cache rw shared:7 ext4 none rw\n", "cannot be read"},
		"a line of something else":      {inKubernetes + "hello\n", "cannot be read"},
	} {
		if err := CheckMounts(c.info, named); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want something about %q", name, err, c.says)
		}
	}
	// what cannot be written to does not matter, whichever of the two says so, nor does what is in one that is named
	for name, info := range map[string]string{
		"a volume that is read-only":   line("/data", "ro,relatime", "ext4", "rw"),
		"a file system that is":        line("/data", "rw,relatime", "iso9660", "ro"),
		"in a directory that is named": line("/tmp/x", "rw", "tmpfs", "rw"),
		"without a source":             inKubernetes + "2300 2210 0:9 / /data ro - tmpfs  rw\n",
		"many optional fields":         inKubernetes + "2300 2210 0:9 / /data ro shared:1 master:2 propagate_from:3 unbindable - tmpfs t rw\n",
	} {
		if err := CheckMounts(info, named); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
