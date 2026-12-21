/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

// Package runlock holds the file locks behind a project's run records
// (projects/<project>/runs/): the lock each live run holds on <id>.lock, and
// the project's start.lock, which serialises starting runs against each other
// and against moving or removing the project. It is shared by the runner,
// which writes the records, and the projects service, which must not rename
// or delete a project while a run in it is live.
package runlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/gofrs/flock"

	"go.bison9.com/maestro/global"
)

// ErrProjectGone is returned by LockStart when the project directory does
// not exist, or was moved or removed while waiting for the lock.
var ErrProjectGone = errors.New("project not found")

// Take creates path with exactly fileMode if it is missing (flock itself
// would use the umask) and takes an exclusive lock on it, waiting if needed.
func Take(path string, fileMode fs.FileMode) (*flock.Flock, error) {
	f, err := global.OpenFileExact(path, os.O_RDONLY|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("failed to create lock file %s: %w", path, err)
	}
	_ = f.Close()
	lock := flock.New(path, flock.SetPermissions(fileMode))
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("failed to acquire lock %s: %w", path, err)
	}
	return lock, nil
}

// TryTake is Take without waiting: it returns a nil lock and no error when
// another open file holds the lock.
func TryTake(path string, fileMode fs.FileMode) (*flock.Flock, error) {
	f, err := global.OpenFileExact(path, os.O_RDONLY|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("failed to create lock file %s: %w", path, err)
	}
	_ = f.Close()
	lock := flock.New(path, flock.SetPermissions(fileMode))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("failed to acquire lock %s: %w", path, err)
	}
	if !locked {
		return nil, nil
	}
	return lock, nil
}

// LockStart takes the start lock of the project in projectDir, creating its
// runs directory (never the project directory) if needed. Like the task set
// locks, start.lock is never removed. If the project directory is missing,
// or was renamed or deleted while this call waited (the lock it got is then
// on a file no longer at its path), it returns an error wrapping
// ErrProjectGone and holds nothing.
func LockStart(projectDir string, dirMode, fileMode fs.FileMode) (*flock.Flock, error) {
	runsDir := filepath.Join(projectDir, global.RunsDir)
	if err := mkdirIn(runsDir, dirMode); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrProjectGone, filepath.Base(projectDir))
		}
		return nil, fmt.Errorf("failed to create runs directory: %w", err)
	}
	path := filepath.Join(runsDir, global.RunStartLockName)
	lock, err := Take(path, fileMode)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrProjectGone, filepath.Base(projectDir))
		}
		return nil, err
	}
	held, err := lock.Stat()
	if err == nil {
		var atPath fs.FileInfo
		atPath, err = os.Stat(path)
		if err == nil && !os.SameFile(held, atPath) {
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		_ = lock.Unlock()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrProjectGone, filepath.Base(projectDir))
		}
		return nil, fmt.Errorf("failed to check lock %s: %w", path, err)
	}
	return lock, nil
}

// mkdirIn creates dir with exactly mode, but only inside an existing parent:
// a missing parent is an fs.ErrNotExist error, never created.
func mkdirIn(dir string, mode fs.FileMode) error {
	if err := os.Mkdir(dir, mode.Perm()); err != nil {
		if os.IsExist(err) {
			if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
				return nil
			}
			return &os.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
		}
		return err
	}
	return os.Chmod(dir, mode.Perm())
}

// Held reports whether another open file holds the lock on path, which means
// the run that owns it is alive. A missing lock file is not held, and is
// never created here. Any other failure to check is an error that names the
// file: it must not be mistaken for a live run.
//
// The check takes a shared lock, which fails only against the exclusive lock
// a live run holds: checks running at the same time, in this process or
// another, never see each other as a live run.
func Held(path string) (bool, error) {
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	locked, err := lock.TryRLock()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("cannot check run lock %s: %w", path, err)
	}
	if locked {
		_ = lock.Unlock()
		return false, nil
	}
	return true, nil
}

// LockPath returns the lock file of the run record at recordPath.
func LockPath(recordPath string) string {
	return strings.TrimSuffix(recordPath, global.RunRecordSuffix) + global.RunLockSuffix
}

// LiveRecords returns the names of the run records in runsDir whose lock is
// held, that is the runs and dispatches in progress in any process. A missing
// directory has none.
func LiveRecords(runsDir string) ([]string, error) {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read runs directory: %w", err)
	}
	var live []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, global.RunRecordSuffix) {
			continue
		}
		held, err := Held(LockPath(filepath.Join(runsDir, name)))
		if err != nil {
			return nil, err
		}
		if held {
			live = append(live, name)
		}
	}
	return live, nil
}
