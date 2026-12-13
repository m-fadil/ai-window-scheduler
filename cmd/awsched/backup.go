package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"awsched/internal/provider"
	"awsched/internal/store"
)

const manifestName = "manifest.json"

type snapshotManifest struct {
	Version     int    `json:"version"`
	Database    string `json:"database_sha256"`
	Credentials string `json:"credentials_sha256"`
}

func snapshotPath(name string, source os.FileInfo) (string, error) {
	path, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	for p := path; p != "/"; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("backup and data paths must not contain symlinks")
		}
		// A second bind mount can name the source without any symlinks.
		if source != nil && os.SameFile(source, info) {
			return "", errors.New("backup directory and DATA_DIR must not overlap")
		}
	}
	return path, nil
}

func (c *cli) snapshotDir(command string, args []string) (string, error) {
	f := c.flags(command)
	if err := parseFlags(f, args); err != nil {
		return "", err
	}
	if f.NArg() != 1 || f.Arg(0) == "" {
		return "", usageError("expected exactly one backup directory")
	}
	from, to := c.dataDir, f.Arg(0)
	if command == "restore" {
		from, to = to, from
	}
	from, err := snapshotPath(from, nil)
	if err != nil {
		return "", err
	}
	source, err := os.Lstat(from)
	if err != nil {
		return "", err
	}
	if !source.IsDir() || from == "/" {
		return "", errors.New("expected a non-root source directory")
	}
	to, err = snapshotPath(to, source)
	if err != nil {
		return "", err
	}
	if command == "restore" {
		c.dataDir = to
		return from, nil
	}
	c.dataDir = from
	return to, nil
}

func (c cli) backup(args []string) error {
	dir, err := c.snapshotDir("backup", args)
	if err != nil {
		return err
	}
	lock, err := c.lockDataDir(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if _, err := os.Lstat(dir); err == nil {
		return errors.New("backup destination already exists; choose a new directory")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".awsched-backup-")
	if err != nil {
		return err
	}
	if err := stageSnapshot(c.dataDir, stage, false); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	if err := renameNew(stage, dir); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	if err := syncSnapshotDir(parent); err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.out, "Backup created. Keep it private; it contains scheduler data and credentials.")
	return err
}

func (c cli) restore(args []string) error {
	dir, err := c.snapshotDir("restore", args)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return err
	}
	lock, err := c.lockDataDir(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if _, err := lock.ReadDir(1); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("restore requires an empty or absent DATA_DIR")
	}
	if err := lock.Chmod(0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(c.dataDir, ".awsched-restore-")
	if err != nil {
		return err
	}
	if err := stageSnapshot(dir, stage, true); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	if err := publishRestore(stage, c.dataDir, lock); err != nil {
		return errors.Join(err, os.RemoveAll(stage))
	}
	_, err = fmt.Fprintln(c.out, "Backup restored.")
	return err
}

func renameNew(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

// DATA_DIR can be a mount point. Keep its inode (and flock), publish the
// database last and roll back only entries that we installed ourselves.
func publishRestore(stage, target string, lock *os.File) error {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name() != "state.db" {
			names = append(names, e.Name())
		}
	}
	names = append(names, "state.db")
	for i, name := range names {
		if err := renameNew(filepath.Join(stage, name), filepath.Join(target, name)); err != nil {
			for _, installed := range names[:i] {
				err = errors.Join(err, renameNew(filepath.Join(target, installed), filepath.Join(stage, installed)))
			}
			return err
		}
	}
	if err := os.Remove(stage); err != nil {
		return err
	}
	return lock.Sync()
}

func syncSnapshotDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// The manifest is only a checksum, never an input list of paths. Both
// commands derive the allowed files independently from the DB and index.
func stageSnapshot(source, stage string, restoring bool) error {
	src, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer dst.Close()
	var expected snapshotManifest
	if restoring {
		if err := readManifest(src, &expected); err != nil {
			return err
		}
		if err := copySnapshotFile(src, "state.db", stage); err != nil {
			return err
		}
	} else if err := compactDatabase(src, stage); err != nil {
		return err
	}
	actual := snapshotManifest{Version: 1}
	actual.Database, err = sealDatabase(dbPath(stage))
	if err != nil {
		return err
	}
	if restoring && expected.Database != actual.Database {
		return errors.New("backup database checksum mismatch")
	}
	db, err := store.OpenBackup(dbPath(stage))
	if err != nil {
		return err
	}
	defer db.Close()
	actual.Credentials, err = provider.CopyBackupCredentials(src, dst, db)
	if err != nil {
		return err
	}
	if restoring {
		if expected.Credentials != actual.Credentials {
			return errors.New("backup credential checksum mismatch")
		}
	} else {
		f, err := dst.OpenFile(manifestName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(f).Encode(actual)
		if err == nil {
			err = f.Sync()
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return syncSnapshotDir(stage)
}

func readManifest(src *os.Root, manifest *snapshotManifest) error {
	f, err := openSnapshotFile(src, manifestName)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil || len(data) > 1024 || json.Unmarshal(data, manifest) != nil || manifest.Version != 1 {
		return errors.New("invalid or unsupported backup manifest")
	}
	return nil
}

func openSnapshotFile(src *os.Root, name string) (*os.File, error) {
	info, err := src.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", name)
	}
	return src.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func copySnapshotFile(src *os.Root, name, target string) error {
	in, err := openSnapshotFile(src, name)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(target, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// Even a read-only WAL connection can create or change -shm on the source.
// Recover a private copy instead; SQLite rebuilds the transient WAL index.
func compactDatabase(src *os.Root, stage string) error {
	work := filepath.Join(stage, ".sqlite")
	if err := os.Mkdir(work, 0o700); err != nil {
		return err
	}
	if err := copySnapshotFile(src, "state.db", work); err != nil {
		return err
	}
	for _, sidecar := range []string{"state.db-wal", "state.db-journal"} {
		if err := copySnapshotFile(src, sidecar, work); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := store.CompactBackup(dbPath(work), dbPath(stage)); err != nil {
		return err
	}
	return os.RemoveAll(work)
}

func sealDatabase(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
