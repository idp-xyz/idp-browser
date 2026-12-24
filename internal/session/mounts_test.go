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

// Kubernetes 1.35 with containerd and runc: read in a pod of the kind cluster on 2026-12-24 that has the volumes of the session pods
// (deploy/kubernetes/session-pods.yaml). Some paths are shortened.
const inKubernetes = `7647 7051 0:1409 / / ro,relatime - overlay overlay rw,lowerdir=/var/lib/containerd/a/fs,upperdir=/var/lib/containerd/b/fs,workdir=/var/lib/containerd/b/work,uuid=on
7649 7647 0:1486 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw
7650 7647 0:1488 / /dev rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
7651 7650 0:1489 / /dev/pts rw,nosuid,noexec,relatime - devpts devpts rw,gid=5,mode=620,ptmxmode=666
7652 7650 0:1517 / /dev/mqueue rw,nosuid,nodev,noexec,relatime - mqueue mqueue rw
7653 7647 0:1522 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro
7654 7653 0:25 / /sys/fs/cgroup ro,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw,nsdelegate
7655 7647 8:48 /var/lib/kubelet/pods/u/volumes/kubernetes.io~empty-dir/profile /profile rw,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7656 7647 0:1358 / /tmp rw,relatime - tmpfs tmpfs rw,size=262144k,noswap
7657 7650 0:1394 / /dev/shm rw,relatime - tmpfs tmpfs rw,size=65536k,noswap
7658 7647 8:48 /var/lib/kubelet/pods/u/etc-hosts /etc/hosts rw,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7659 7650 8:48 /var/lib/kubelet/pods/u/containers/m/cf291c51 /dev/termination-log rw,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7660 7647 8:48 /var/lib/containerd/io.containerd.grpc.v1.cri/sandboxes/s/hostname /etc/hostname ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7661 7647 8:48 /var/lib/containerd/io.containerd.grpc.v1.cri/sandboxes/s/resolv.conf /etc/resolv.conf ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7662 7647 8:48 /var/lib/kubelet/pods/u/volumes/kubernetes.io~configmap/manager-key /etc/idp/manager ro,relatime - ext4 /dev/sdd rw,discard,errors=remount-ro,data=ordered
7295 7649 0:1486 /bus /proc/bus ro,nosuid,nodev,noexec,relatime - proc proc rw
7296 7649 0:1486 /fs /proc/fs ro,nosuid,nodev,noexec,relatime - proc proc rw
7297 7649 0:1486 /irq /proc/irq ro,nosuid,nodev,noexec,relatime - proc proc rw
7298 7649 0:1486 /sys /proc/sys ro,nosuid,nodev,noexec,relatime - proc proc rw
7299 7649 0:1486 /sysrq-trigger /proc/sysrq-trigger ro,nosuid,nodev,noexec,relatime - proc proc rw
7300 7649 0:1505 / /proc/acpi ro,relatime - tmpfs tmpfs ro
7301 7649 0:1488 /null /proc/interrupts rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
7302 7649 0:1488 /null /proc/kcore rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
7303 7649 0:1488 /null /proc/keys rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
7304 7649 0:1488 /null /proc/timer_list rw,nosuid - tmpfs tmpfs rw,size=65536k,mode=755
7305 7649 0:1507 / /proc/scsi ro,relatime - tmpfs tmpfs ro
7306 7653 0:1508 / /sys/firmware ro,relatime - tmpfs tmpfs ro
`

// The same pod under RuntimeClass gvisor (runsc release-20260126.0, platform kvm). gVisor calls its /dev "dev", has /dev/shm in the memory of its
// sandbox and the other volumes at the host (9p), and shows version 1 of the cgroups in a tmpfs that is read-only.
const inGVisor = `34 33 0:33 / / ro - 9p none ro,trans=fd,rfdno=111,wfdno=111,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=fscache,disable_fifo_open,overlayfs_stale_read,directfs
35 34 0:34 / /tmp rw - 9p none rw,trans=fd,rfdno=113,wfdno=113,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
37 34 0:35 / /dev rw,nosuid - dev none rw,mode=0755
38 34 0:36 / /sys ro,noexec,nosuid - sysfs none ro,dentry_cache_limit=1000
39 34 0:37 / /proc rw,noexec,nosuid - proc none rw,dentry_cache_limit=1000
40 37 0:21 / /dev/pts rw,noexec,nosuid - devpts none rw
41 37 0:38 / /dev/shm rw - tmpfs none rw
42 34 0:39 / /profile rw - 9p none rw,trans=fd,rfdno=112,wfdno=112,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
43 34 0:40 / /etc/hosts rw - 9p none rw,trans=fd,rfdno=114,wfdno=114,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
44 34 0:41 / /etc/hostname ro - 9p none ro,trans=fd,rfdno=116,wfdno=116,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
45 38 0:42 / /sys/fs/cgroup ro,noexec,nosuid - tmpfs none ro
46 45 0:9 /c /sys/fs/cgroup/cpu rw - cgroup none rw,cpu
47 45 0:10 /c /sys/fs/cgroup/cpuacct rw - cgroup none rw,cpuacct
48 45 0:11 /c /sys/fs/cgroup/cpuset rw - cgroup none rw,cpuset
49 45 0:12 /c /sys/fs/cgroup/devices rw - cgroup none rw,devices
50 45 0:13 /c /sys/fs/cgroup/job rw - cgroup none rw,job
51 45 0:14 /c /sys/fs/cgroup/memory rw - cgroup none rw,memory
52 45 0:15 /c /sys/fs/cgroup/pids rw - cgroup none rw,pids
53 34 0:43 / /etc/resolv.conf ro - 9p none ro,trans=fd,rfdno=117,wfdno=117,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
54 34 0:44 / /etc/idp/manager ro - 9p none ro,trans=fd,rfdno=118,wfdno=118,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
55 37 0:45 / /dev/termination-log rw - 9p none rw,trans=fd,rfdno=115,wfdno=115,aname=/,dfltuid=4294967294,dfltgid=4294967294,dcache=1000,cache=remote_revalidating,disable_fifo_open,directfs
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
