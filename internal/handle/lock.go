package handle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/brettinternet/worklease/internal/privfs"
	"github.com/brettinternet/worklease/internal/reason"
)

var afterLockOpenForTest = func() {}

type Lock struct {
	f          *os.File
	parent     *os.File
	path       string
	parentPath string
	parentID   fileIdentity
	lockName   string
	lockID     fileIdentity
}

func lockFromFiles(path string, parent *os.File, name string, f *os.File, lockST, parentST *privfs.Stat) *Lock {
	return &Lock{f: f, parent: parent, path: path, parentPath: filepath.Dir(path), parentID: identity(parentST), lockName: name, lockID: identity(lockST)}
}

func AcquireExistingLock(ctx context.Context, path string) (*Lock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent, name, absolute, err := openParent(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Lock{}, nil
	}
	if err != nil {
		return nil, err
	}
	parentST, err := validateParentFD(parent)
	if err != nil {
		parent.Close()
		return nil, err
	}
	lockST, err := statAt(parent, name)
	if errors.Is(err, os.ErrNotExist) {
		parent.Close()
		return &Lock{}, nil
	}
	if err != nil || validateLeafStat(&lockST, true) != nil {
		parent.Close()
		return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	f, err := privfs.OpenAt(parent, name, os.O_RDONLY, 0)
	if err != nil {
		parent.Close()
		return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	openedST, statErr := statFD(f)
	if statErr != nil || validateLeafStat(&openedST, true) != nil || !sameIdentity(identity(&lockST), identity(&openedST)) {
		f.Close()
		parent.Close()
		return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	afterLockOpenForTest()
	for {
		err = privfs.TryLock(f, false)
		if err == nil {
			if err = verifyLockPath(parent, name, identity(&openedST)); err == nil {
				err = verifyParentPath(absolute, identity(&parentST))
			}
			if err != nil {
				f.Close()
				parent.Close()
				return nil, err
			}
			return lockFromFiles(absolute, parent, name, f, &openedST, &parentST), nil
		}
		if !errors.Is(err, privfs.ErrLocked) {
			f.Close()
			parent.Close()
			return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock cannot be acquired")
		}
		select {
		case <-ctx.Done():
			f.Close()
			parent.Close()
			return nil, newHandleError(reason.ReasonHandleInUse, "handle is in use")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func AcquireLock(ctx context.Context, path string) (*Lock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent, name, absolute, err := openParent(path)
	if err != nil {
		return nil, err
	}
	parentST, err := validateParentFD(parent)
	if err != nil {
		parent.Close()
		return nil, err
	}
	var f *os.File
	for attempt := 0; attempt < 8; attempt++ {
		f, err = privfs.OpenAt(parent, name, os.O_RDWR|os.O_CREATE, 0o600)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		parent.Close()
		return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	lockST, err := statFD(f)
	if err != nil || validateLeafStat(&lockST, true) != nil {
		f.Close()
		parent.Close()
		return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	afterLockOpenForTest()
	for {
		err = privfs.TryLock(f, true)
		if err == nil {
			if err = verifyLockPath(parent, name, identity(&lockST)); err == nil {
				err = verifyParentPath(absolute, identity(&parentST))
			}
			if err != nil {
				f.Close()
				parent.Close()
				return nil, err
			}
			return lockFromFiles(absolute, parent, name, f, &lockST, &parentST), nil
		}
		if !errors.Is(err, privfs.ErrLocked) {
			f.Close()
			parent.Close()
			return nil, newHandleError(reason.ReasonHandleUnsafe, "handle lock cannot be acquired")
		}
		select {
		case <-ctx.Done():
			f.Close()
			parent.Close()
			return nil, newHandleError(reason.ReasonHandleInUse, "handle is in use")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func verifyLockPath(parent *os.File, name string, expected fileIdentity) error {
	st, err := statAt(parent, name)
	if err != nil || validateLeafStat(&st, true) != nil || !sameIdentity(expected, identity(&st)) {
		return newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	return nil
}
func AcquireLocks(ctx context.Context, paths ...string) ([]*Lock, error) {
	canonical := make([]string, len(paths))
	for i, p := range paths {
		v, err := canonicalPath(p)
		if err != nil {
			return nil, err
		}
		canonical[i] = v
	}
	for i := 0; i < len(canonical); i++ {
		for j := i + 1; j < len(canonical); j++ {
			if canonical[i] == canonical[j] {
				return nil, newHandleError(reason.ReasonCredentialSourceConflict, "transfer destinations must be distinct")
			}
			if canonical[j] < canonical[i] {
				canonical[i], canonical[j] = canonical[j], canonical[i]
			}
		}
	}
	locks := make([]*Lock, 0, len(canonical))
	for _, p := range canonical {
		l, e := AcquireLock(ctx, p)
		if e != nil {
			for _, held := range locks {
				held.Close()
			}
			return nil, e
		}
		locks = append(locks, l)
	}
	return locks, nil
}
func (l *Lock) validateFor(path string) (string, error) {
	if l == nil || l.f == nil || l.parent == nil {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle lock is unavailable")
	}
	if !l.Matches(path) {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle lock does not match path")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	absolute = filepath.Clean(absolute)
	parent, name, canonical, err := openParent(absolute)
	if err != nil {
		return "", err
	}
	st, statErr := validateParentFD(parent)
	parent.Close()
	if statErr != nil || filepath.Dir(canonical) != l.parentPath || !sameIdentity(l.parentID, identity(&st)) {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	parentST, statErr := validateParentFD(l.parent)
	if statErr != nil || !sameIdentity(l.parentID, identity(&parentST)) {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle path is unsafe")
	}
	fdST, statErr := statFD(l.f)
	if statErr != nil || validateLeafStat(&fdST, true) != nil || !sameIdentity(l.lockID, identity(&fdST)) {
		return "", newHandleError(reason.ReasonHandleUnsafe, "handle lock is unsafe")
	}
	if err := verifyLockPath(l.parent, l.lockName, l.lockID); err != nil {
		return "", err
	}
	return name, nil
}
func (l *Lock) Read(path string) (Handle, error) {
	name, err := l.validateFor(path)
	if err != nil {
		return Handle{}, err
	}
	h, err := readAt(l.parent, name)
	if err != nil {
		return Handle{}, err
	}
	if _, err = l.validateFor(path); err != nil {
		return Handle{}, err
	}
	return h, nil
}
func (l *Lock) Write(path string, h Handle) error {
	name, err := l.validateFor(path)
	if err != nil {
		return err
	}
	if err := writeAt(l.parent, name, h); err != nil {
		return err
	}
	return l.validateAfter(path)
}

// ReplaceReady atomically replaces one exactly revalidated ready handle. It is
// used only after an external authority has established that the old epoch is
// inactive; ordinary writes retain the local-expiry overwrite guard.
func (l *Lock) ReplaceReady(path string, expected, next Handle) error {
	name, err := l.validateFor(path)
	if err != nil {
		return err
	}
	old, err := readAt(l.parent, name)
	if err != nil {
		return err
	}
	if old.State != "ready" || !reflect.DeepEqual(old, expected) {
		return newHandleError(reason.ReasonHandleInUse, "handle changed before replacement")
	}
	if err := writeAt(l.parent, name, next, &expected); err != nil {
		return err
	}
	return l.validateAfter(path)
}
func (l *Lock) Remove(path string) error {
	name, err := l.validateFor(path)
	if err != nil {
		return err
	}
	if err := removeAt(l.parent, name); err != nil {
		return err
	}
	return l.validateAfter(path)
}

// MoveNoReplace copies a handle byte-for-byte and then removes the source while
// both path locks are held. It never replaces an existing destination. A crash
// or source-removal failure can leave both files for explicit recovery, but
// never loses either record.
func MoveNoReplace(sourceLock *Lock, source string, destinationLock *Lock, destination string) error {
	if _, err := sourceLock.validateFor(source); err != nil {
		return err
	}
	if _, err := destinationLock.validateFor(destination); err != nil {
		return err
	}
	data, err := ReadOwnerPrivate(source, RemoteMaxBytes)
	if err != nil {
		return err
	}
	if err = WriteOwnerPrivateNoReplace(destination, data, RemoteMaxBytes); err != nil {
		return err
	}
	if err = sourceLock.Remove(source); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, fmt.Sprintf("legacy handle copied but could not be removed; recover explicitly with --handle %s or --handle %s", source, destination))
	}
	return destinationLock.validateAfter(destination)
}

var afterArchiveCopyForTest = func() {}

// ArchiveNoReplace durably copies one validated handle byte-for-byte to a new
// owner-private path before removing the exact source contents. The caller must
// hold sourceLock. Destination collisions and concurrent source replacement
// fail closed; either the source or the durable archive (and sometimes both)
// retains the complete recovery record.
func ArchiveNoReplace(sourceLock *Lock, source, destination string, expected Handle) error {
	sourcePath, err := canonicalPath(source)
	if err != nil {
		return err
	}
	destinationPath, err := canonicalPath(destination)
	if err != nil {
		return err
	}
	if sourcePath == destinationPath {
		return newHandleError(reason.ReasonCredentialSourceConflict, "archive destination must differ from the handle")
	}
	if _, err = sourceLock.validateFor(sourcePath); err != nil {
		return err
	}
	data, err := ReadOwnerPrivate(sourcePath, RemoteMaxBytes)
	if err != nil {
		return err
	}
	current, err := decode(data)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, expected) {
		return newHandleError(reason.ReasonHandleInUse, "handle changed before archival")
	}
	if err = WriteOwnerPrivateNoReplace(destinationPath, data, RemoteMaxBytes); err != nil {
		return err
	}
	afterArchiveCopyForTest()
	if err = RemoveOwnerPrivateIfContent(sourcePath, data, RemoteMaxBytes); err != nil {
		return reason.New(reason.ReasonHandleWriteFailed, "handle was archived but the source could not be removed safely").With("recoveryHint", fmt.Sprintf("recover with --handle %s; inspect the original path before changing either copy", destinationPath))
	}
	return sourceLock.validateAfter(sourcePath)
}
func (l *Lock) validateAfter(path string) error {
	_, err := l.validateFor(path)
	return err
}
func (l *Lock) ClearPending(path string, h *Handle) error {
	if h == nil {
		return nil
	}
	if h.Revision > 0 && !h.ExpiresAt.IsZero() {
		h.State, h.PendingRequest = "ready", nil
		return l.Write(path, *h)
	}
	return l.Remove(path)
}

// Path returns the lock pathname bound to this descriptor.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Matches reports whether this lock protects path's sibling lock pathname.
func (l *Lock) Matches(path string) bool {
	if l == nil || l.f == nil {
		return false
	}
	canonical, err := canonicalPath(path + ".lock")
	return err == nil && canonical == l.path
}

func (l *Lock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	e := privfs.Unlock(l.f)
	if ce := l.f.Close(); e == nil {
		e = ce
	}
	if l.parent != nil {
		if ce := l.parent.Close(); e == nil {
			e = ce
		}
	}
	return e
}
