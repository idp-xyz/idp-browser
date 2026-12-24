package session

import (
	"fmt"
	"os"
	"path/filepath"
)

// CheckEmpty says whether the writable directories of the container hold nothing: the pod asks before it calls itself fresh, and
// does not start when they do (platform design, section 2). On Kubernetes a pod serves one session and is deleted; should its
// container be started again first, the mark of the claim is still there. In compose the container is started again after a
// session, with new tmpfs mounts, and what the session before left must not be in them. Nothing is deleted here: a pod that finds
// something is not to be used. A directory that is not there is an error, because a name that is written wrong would hide one.
// This is order between sessions, not a defence against a browser that was taken over: that one can delete the mark.
func CheckEmpty(dirs []string) error {
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
			return fmt.Errorf("%q is not one of the container's writable directories", dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil { // also when a process of the session before has taken the permissions away
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("%s is not empty: %d entries are left in it", dir, len(entries))
		}
	}
	return nil
}

// claimMark is the file that says that this pod has had its session. Nothing ever removes it.
const claimMark = "claimed"

// MarkClaimed leaves the mark, before anything else is done with a claim.
func MarkClaimed(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, claimMark), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	return f.Close()
}
