package handle

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/brettinternet/worklease/internal/privfs"
	"github.com/brettinternet/worklease/internal/reason"
)

func ReadCredential(path string) (string, error) {
	b, err := ReadOwnerPrivate(path, MaxCredentialBytes)
	if err != nil {
		return "", newHandleError(reason.ReasonCredentialUnsafe, "credential source cannot be read safely")
	}
	return readCredential(bytes.NewReader(b))
}
func ReadBoundedFD(fd int, max int64) ([]byte, error) {
	if fd < 0 || max < 0 {
		return nil, newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor is invalid")
	}
	file, e := privfs.DupDescriptor(fd, "bounded-input")
	if e != nil {
		return nil, newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor cannot be read")
	}
	defer file.Close()
	data, e := io.ReadAll(io.LimitReader(file, max+1))
	if e != nil || int64(len(data)) > max {
		return nil, newHandleError(reason.ReasonCredentialUnsafe, "credential source is oversized")
	}
	return data, nil
}

func WriteBoundedFD(fd int, data []byte, max int64) error {
	if fd < 0 || max < 0 || int64(len(data)) > max {
		return newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor is invalid")
	}
	file, err := privfs.DupDescriptor(fd, "bounded-output")
	if err != nil {
		return newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor cannot be written")
	}
	if _, err = file.Write(data); err == nil {
		err = file.Close()
	} else {
		_ = file.Close()
	}
	if err != nil {
		return newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor cannot be written")
	}
	return nil
}

func ReadCredentialFD(fd int) (string, error) {
	if fd < 0 {
		return "", newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor is invalid")
	}
	file, e := privfs.DupDescriptor(fd, "credential")
	if e != nil {
		return "", newHandleError(reason.ReasonCredentialUnsafe, "credential descriptor cannot be read")
	}
	defer file.Close()
	return readCredential(file)
}
func readCredential(r io.Reader) (string, error) {
	b, e := io.ReadAll(io.LimitReader(r, MaxCredentialBytes+1))
	if e != nil || len(b) > MaxCredentialBytes {
		return "", newHandleError(reason.ReasonCredentialUnsafe, "credential source is oversized")
	}
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	v := string(b)
	if len(v) != 64 {
		return "", newHandleError(reason.ReasonCredentialMalformed, "credential is malformed")
	}
	if err := validateToken(v); err != nil {
		return "", err
	}
	return v, nil
}

// StoreCredential durably creates an owner-private credential file. The
// plaintext is accepted only in memory and is never part of a profile or
// request record.
func StoreCredential(path, credential string) error {
	return storeCredential(path, credential, false)
}

// StoreCredentialNoReplace creates an enrollment credential without replacing
// an existing enrolled credential.
func StoreCredentialNoReplace(path, credential string) error {
	return storeCredential(path, credential, true)
}

func storeCredential(path, credential string, noReplace bool) error {
	if err := validateToken(credential); err != nil {
		return err
	}
	parent := filepath.Dir(path)
	if err := EnsureOwnerPrivateDir(parent); err != nil {
		return newHandleError(reason.ReasonCredentialUnsafe, "credential source directory is unsafe")
	}
	if noReplace {
		return WriteOwnerPrivateNoReplace(path, []byte(credential+"\n"), MaxCredentialBytes+1)
	}
	return WriteOwnerPrivate(path, []byte(credential+"\n"), MaxCredentialBytes+1)
}

// ReadOwnerPrivate reads a bounded owner-private regular file without
// following a replaced leaf and while pinning the opened parent.
func ReadOwnerPrivate(path string, max int64) ([]byte, error) {
	parent, name, absolute, err := openParent(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return nil, err
	}
	if err = verifyParentPath(absolute, identity(&st)); err != nil {
		return nil, err
	}
	f, err := privfs.OpenAt(parent, name, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, newHandleError(reason.ReasonHandleUnsafe, "private file is unsafe")
	}
	defer f.Close()
	leaf, err := statFD(f)
	if err != nil || validateLeafStat(&leaf, true) != nil {
		return nil, newHandleError(reason.ReasonHandleUnsafe, "private file is unsafe")
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, newHandleError(reason.ReasonHandleMalformed, "private file is oversized")
	}
	if err = verifyParentPath(absolute, identity(&st)); err != nil {
		return nil, err
	}
	return b, nil
}

// WriteOwnerPrivate atomically writes a bounded owner-private file using the
// pinned parent descriptor. The parent must already be owner-private.
func WriteOwnerPrivate(path string, data []byte, max int64) error {
	return writeOwnerPrivate(path, data, max, false)
}

// WriteOwnerPrivateNoReplace atomically creates a private file and fails if
// another record already occupies the leaf.
func WriteOwnerPrivateNoReplace(path string, data []byte, max int64) error {
	return writeOwnerPrivate(path, data, max, true)
}
func writeOwnerPrivate(path string, data []byte, max int64, noReplace bool) error {
	if int64(len(data)) > max {
		return newHandleError(reason.ReasonHandleWriteFailed, "private file is oversized")
	}
	parent, name, absolute, err := openParent(path)
	if errors.Is(err, os.ErrNotExist) {
		return newHandleError(reason.ReasonHandleUnsafe, "private path is unsafe")
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return err
	}
	if err = verifyParentPath(absolute, identity(&st)); err != nil {
		return err
	}
	tmpName := "." + name + ".tmp-" + randomName()
	tmp, err := privfs.OpenAt(parent, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "private file cannot be written")
	}
	defer privfs.UnlinkAt(parent, tmpName)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if ce := tmp.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "private file cannot be written")
	}
	if noReplace {
		err = privfs.LinkAt(parent, tmpName, name)
		if err == nil {
			err = privfs.UnlinkAt(parent, tmpName)
		}
	} else {
		err = privfs.RenameAt(parent, tmpName, name)
	}
	if err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "private file cannot be written")
	}
	if err = privfs.SyncDir(parent); err != nil {
		return newHandleError(reason.ReasonHandleWriteFailed, "private file cannot be written")
	}
	return verifyParentPath(absolute, identity(&st))
}

// RemoveOwnerPrivate removes an owner-private file through its pinned parent.
// ListOwnerPrivateNames returns the names of regular private files in an
// owner-private directory while pinning that directory's identity.
func ListOwnerPrivateNames(path string) ([]string, error) {
	if !filepath.IsAbs(path) {
		return nil, newHandleError(reason.ReasonHandleUnsafe, "private directory must be absolute")
	}
	parent, _, absolute, err := openParent(filepath.Join(path, ".list"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return nil, err
	}
	entries, err := parent.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// RemoveOwnerPrivateIfContent atomically quarantines an owner-private file,
// then removes it only when its bounded contents match the caller's prior read.
func RemoveOwnerPrivateIfContent(path string, expected []byte, max int64) error {
	if int64(len(expected)) > max {
		return newHandleError(reason.ReasonHandleMalformed, "private file is oversized")
	}
	parent, name, absolute, err := openParent(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return newHandleError(reason.ReasonHandleUnsafe, "private path is unsafe")
	}
	defer parent.Close()
	parentST, err := validateParentFD(parent)
	if err != nil {
		return err
	}
	if err = verifyParentPath(absolute, identity(&parentST)); err != nil {
		return err
	}
	quarantine := "." + name + ".remove-" + randomName()
	if err = privfs.RenameAt(parent, name, quarantine); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return os.ErrNotExist
		}
		return newHandleError(reason.ReasonHandleUnsafe, "private file cannot be quarantined")
	}
	restore := true
	defer func() {
		if restore {
			if privfs.LinkAt(parent, quarantine, name) == nil {
				_ = privfs.UnlinkAt(parent, quarantine)
			}
		}
	}()
	file, err := privfs.OpenAt(parent, quarantine, os.O_RDONLY, 0)
	if err != nil {
		return newHandleError(reason.ReasonHandleUnsafe, "private file is unsafe")
	}
	leafST, err := statFD(file)
	if err != nil || validateLeafStat(&leafST, true) != nil {
		_ = file.Close()
		return newHandleError(reason.ReasonHandleUnsafe, "private file is unsafe")
	}
	contents, err := io.ReadAll(io.LimitReader(file, max+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || int64(len(contents)) > max {
		return newHandleError(reason.ReasonHandleMalformed, "private file cannot be read safely")
	}
	current, err := statAt(parent, quarantine)
	if err != nil || validateLeafStat(&current, true) != nil || !sameIdentity(identity(&leafST), identity(&current)) || !bytes.Equal(contents, expected) {
		return newHandleError(reason.ReasonHandleUnsafe, "private file changed before removal")
	}
	if err = privfs.UnlinkAt(parent, quarantine); err != nil {
		return newHandleError(reason.ReasonHandleUnsafe, "private file cannot be removed")
	}
	restore = false
	if err = privfs.SyncDir(parent); err != nil {
		return newHandleError(reason.ReasonHandleUnsafe, "private file removal cannot be synchronized")
	}
	return verifyParentPath(absolute, identity(&parentST))
}

func RemoveOwnerPrivate(path string) error {
	parent, name, absolute, err := openParent(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return newHandleError(reason.ReasonHandleUnsafe, "private path is unsafe")
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return err
	}
	if err = verifyParentPath(absolute, identity(&st)); err != nil {
		return err
	}
	if err = removeAt(parent, name); err != nil {
		return err
	}
	return verifyParentPath(absolute, identity(&st))
}

// ClearPending restores a handle after its pending request provably did not
// commit. A usable credential returns to the ready state; a pending grant that
// never committed is removed so the slot is free again.
