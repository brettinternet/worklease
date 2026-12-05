package handle

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/privfs"
	"github.com/brettinternet/worklease/internal/reason"
)

// fileIdentity is the stable identity used to bind a pathname to an opened
// descriptor. Device and inode are sufficient for the local filesystem
// integrity boundary; this package does not attempt to fence a hostile UID.
type fileIdentity = privfs.ID

func identity(st *privfs.Stat) fileIdentity { return st.ID }
func sameIdentity(a, b fileIdentity) bool   { return a == b }

func statFD(f *os.File) (privfs.Stat, error)                { return privfs.StatFile(f) }
func statAt(dir *os.File, name string) (privfs.Stat, error) { return privfs.StatAt(dir, name) }
func validateParentFD(f *os.File) (privfs.Stat, error) {
	st, err := statFD(f)
	if err != nil {
		return st, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	if !st.Dir || !st.Owned || !st.Private || st.Nlink == 0 {
		return st, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	return st, nil
}
func validateLeafStat(st *privfs.Stat, requirePrivate bool) error {
	if !st.Regular || !st.Owned || st.Nlink != 1 || (requirePrivate && !st.Private) {
		return newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	return nil
}

// openParent walks every ancestor through an opened descriptor. No component
// is followed as a symlink, and only the final directory is subject to the
// owner/private policy (system ancestors such as /tmp cannot be private).
func canonicalPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	absolute = filepath.Clean(absolute)
	// macOS exposes these system directories through symlink aliases. Resolve
	// only those fixed system aliases; user-controlled ancestors remain
	// subject to O_NOFOLLOW below.
	if runtime.GOOS == "darwin" {
		if strings.HasPrefix(absolute, "/var/") {
			absolute = "/private" + absolute
		} else if strings.HasPrefix(absolute, "/tmp/") {
			absolute = "/private" + absolute
		}
	}
	return absolute, nil
}

// EnsureOwnerPrivateDir creates a directory tree without following a
// symlink and verifies the final directory is owner-private.
func EnsureOwnerPrivateDir(path string) error {
	absolute, err := canonicalPath(path)
	if err != nil {
		return err
	}
	f, current, parts, err := privfs.OpenRoot(absolute)
	if err != nil {
		return err
	}
	for _, part := range parts {
		current = filepath.Join(current, part)
		next, e := privfs.OpenDirAt(f, part)
		if errors.Is(e, os.ErrNotExist) {
			// Another owner process may create this component concurrently.
			// Open and validate it below even when mkdir reports EEXIST.
			if e = privfs.MkdirAt(f, part); e == nil || errors.Is(e, os.ErrExist) {
				next, e = privfs.OpenDirAt(f, part)
			}
		}
		_ = f.Close()
		if e != nil {
			return unsafeComponent(current, absolute, "private directory is unsafe")
		}
		f = next
	}
	defer f.Close()
	if err = privfs.MakePrivate(f); err != nil {
		return newHandleError(reason.ReasonHandleUnsafe, "private directory is unsafe")
	}
	_, err = validateParentFD(f)
	return err
}

func openParent(path string) (*os.File, string, string, error) {
	absolute, err := canonicalPath(path)
	if err != nil {
		return nil, "", "", err
	}
	parent, name := filepath.Dir(absolute), filepath.Base(absolute)
	if name == "." || name == string(filepath.Separator) || parent == absolute {
		return nil, "", "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	f, current, parts, err := privfs.OpenRoot(parent)
	if err != nil {
		return nil, "", "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	for _, part := range parts {
		current = filepath.Join(current, part)
		next, openErr := privfs.OpenDirAt(f, part)
		_ = f.Close()
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				return nil, "", "", os.ErrNotExist
			}
			return nil, "", "", unsafeComponent(current, absolute, "handle path is unsafe")
		}
		f = next
	}
	if _, err := validateParentFD(f); err != nil {
		_ = f.Close()
		return nil, "", "", err
	}
	return f, name, absolute, nil
}
func verifyParentPath(path string, expected fileIdentity) error {
	p, _, _, err := openParent(path)
	if err != nil {
		return err
	}
	defer p.Close()
	st, err := validateParentFD(p)
	if err != nil || !sameIdentity(expected, identity(&st)) {
		return newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	return nil
}

// ValidateMetadata checks metadata without opening or reading the leaf.
func ValidateMetadata(path string) (present bool, err error) {
	parent, name, _, err := openParent(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, os.ErrNotExist
	}
	if err != nil {
		return false, err
	}
	defer parent.Close()
	st, err := statAt(parent, name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	if err := validateLeafStat(&st, true); err != nil {
		return false, err
	}
	return true, nil
}

func readAt(parent *os.File, name string) (Handle, error) {
	f, openErr := privfs.OpenAt(parent, name, os.O_RDONLY, 0)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is missing")
		}
		return Handle{}, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	defer f.Close()
	st, err := statFD(f)
	if err != nil {
		return Handle{}, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	if err := validateLeafStat(&st, true); err != nil {
		return Handle{}, err
	}
	b, err := io.ReadAll(io.LimitReader(f, RemoteMaxBytes+1))
	if err != nil || len(b) > RemoteMaxBytes {
		return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is oversized")
	}
	h, err := decode(b)
	if err != nil {
		return Handle{}, err
	}
	current, err := statAt(parent, name)
	if err != nil || validateLeafStat(&current, true) != nil || !sameIdentity(identity(&st), identity(&current)) {
		return Handle{}, newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	return h, nil
}

func writeAt(parent *os.File, name string, h Handle, expected ...*Handle) error {
	b, err := encoded(h)
	if err != nil {
		return err
	}
	if st, statErr := statAt(parent, name); statErr == nil {
		if err := validateLeafStat(&st, true); err != nil {
			return err
		}
		old, readErr := readAt(parent, name)
		if readErr != nil {
			return readErr
		}
		if old.AuthorityID != h.AuthorityID {
			return newHandleError(reason.ReasonAuthorityMismatch, "handle authority does not match")
		}
		if old.State == "pending" && old.ClaimID != h.ClaimID {
			return newHandleError(reason.ReasonHandleInUse, "pending handle is in use")
		}
		replacingExpectedReady := len(expected) == 1 && expected[0] != nil && old.State == "ready" && reflect.DeepEqual(old, *expected[0])
		if old.State == "ready" && old.ClaimID != h.ClaimID && old.ExpiresAt.After(time.Now()) && !replacingExpectedReady {
			return newHandleError(reason.ReasonHandleInUse, "active handle is in use")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	tmpName := "." + name + ".tmp-" + randomName()
	tmp, err := privfs.OpenAt(parent, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be written")
	}
	defer privfs.UnlinkAt(parent, tmpName)
	tmpST, statErr := statFD(tmp)
	if statErr != nil || validateLeafStat(&tmpST, true) != nil {
		_ = tmp.Close()
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be written")
	}
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be written")
	}
	if err = privfs.RenameAt(parent, tmpName, name); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be written")
	}
	if err = privfs.SyncDir(parent); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be written")
	}
	return nil
}

func randomName() string {
	var b [8]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "random"
	}
	return hex.EncodeToString(b[:])
}
func removeAt(parent *os.File, name string) error {
	st, err := statAt(parent, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	if err := validateLeafStat(&st, false); err != nil {
		return err
	}
	if err := privfs.UnlinkAt(parent, name); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be removed")
	}
	if err := privfs.SyncDir(parent); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "handle cannot be removed")
	}
	return nil
}
