package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"awsched/internal/store"
)

const (
	maxCredentials  = 8 << 20
	credentialIndex = "credentials.json"
)

type credentialEntry struct {
	Provider string          `json:"provider"`
	File     string          `json:"file,omitempty"`
	Creds    json.RawMessage `json:"creds,omitempty"` // legacy inline credentials
}

const indexLock = ".credentials.lock"

func accountLock(id string) string { return ".credentials-" + id + ".lock" }

type credentialFile map[string]credentialEntry

func accountCredentialPath(id, name string) (string, error) {
	if !store.ValidID(id) {
		return "", errors.New("invalid credential account ID")
	}
	spec, ok := Get(name)
	if !ok {
		return "", errors.New("unknown credential provider")
	}
	return filepath.Join(id, spec.credentialFilename), nil
}

func readPrivate(root *os.Root, path string) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a private regular file (0600)", path)
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, maxCredentials)
}

func readIndex(root *os.Root) (credentialFile, error) {
	data, err := readPrivate(root, credentialIndex)
	if errors.Is(err, os.ErrNotExist) {
		return make(credentialFile), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read credentials.json: %w", err)
	}
	var entries credentialFile
	if json.Unmarshal(data, &entries) != nil || entries == nil {
		return nil, errors.New("credentials.json must be a JSON object keyed by account ID")
	}
	return entries, nil
}

func credentialDir(root *os.Root, id string, create bool) (*os.Root, error) {
	if create {
		if err := root.Mkdir(id, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := root.Lstat(id)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("credential folder %s must be a private directory (0700)", id)
	}
	return root.OpenRoot(id)
}

// The daemon normally reads one volume. Cache only immutable routing
// metadata, never legacy inline secrets or account credential file contents.
// Writers always read a private, up-to-date copy under the index lock.
var routes struct {
	sync.Mutex
	info    os.FileInfo
	entries credentialFile
}

func lookupCredential(root *os.Root, id string) (credentialEntry, bool, error) {
	routes.Lock()
	defer routes.Unlock()
	info, err := root.Lstat(credentialIndex)
	if errors.Is(err, os.ErrNotExist) {
		return credentialEntry{}, false, nil
	}
	if err != nil {
		return credentialEntry{}, false, fmt.Errorf("read credentials.json: %w", err)
	}
	if routes.info == nil || !os.SameFile(routes.info, info) || routes.info.Mode() != info.Mode() ||
		routes.info.Size() != info.Size() || routes.info.Sys().(*syscall.Stat_t).Ctim != info.Sys().(*syscall.Stat_t).Ctim {
		entries, err := readIndex(root)
		if err != nil {
			return credentialEntry{}, false, err
		}
		for key, entry := range entries {
			if len(entry.Creds) != 0 {
				entry.Creds = json.RawMessage("null")
				entries[key] = entry
			}
		}
		routes.info, routes.entries = info, entries
	}
	entry, ok := routes.entries[id]
	return entry, ok, nil
}

func openCredential(root *os.Root, id, name string) (*os.Root, string, error) {
	path, err := accountCredentialPath(id, name)
	if err != nil {
		return nil, "", err
	}
	entry, ok, err := lookupCredential(root, id)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", errors.New("credentials missing; use awsched account credentials replace")
	}
	if entry.Provider != name {
		return nil, "", errors.New("credentials provider does not match the registered account")
	}
	if len(entry.Creds) != 0 || entry.File != path {
		return nil, "", fmt.Errorf("credential file for %s must be %s; start awsched serve to migrate a legacy index", id, path)
	}
	account, err := credentialDir(root, id, false)
	return account, filepath.Base(path), err
}

func readCredential(dir, id, name string) (json.RawMessage, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	account, file, err := openCredential(root, id, name)
	if err != nil {
		return nil, err
	}
	defer account.Close()
	return readPrivate(account, file)
}

// OperationalCredentials contains validated original credential file bytes.
type OperationalCredentials struct {
	name string
	raw  json.RawMessage
}

// Digest identifies the exact bytes of a pending import without storing them in SQLite.
func (c OperationalCredentials) Digest() [sha256.Size]byte { return sha256.Sum256(c.raw) }

// ReadOperationalCredentials reads at most the credential size limit and
// validates credentials locally, without contacting the provider.
func ReadOperationalCredentials(name string, input io.Reader) (OperationalCredentials, error) {
	raw, err := readBounded(input, maxCredentials)
	if err != nil {
		return OperationalCredentials{}, fmt.Errorf("read credentials: %w", err)
	}
	if err := validateOperationalCredentials(name, raw); err != nil {
		return OperationalCredentials{}, err
	}
	return OperationalCredentials{name: name, raw: raw}, nil
}

func validateOperationalCredentials(name string, raw json.RawMessage) error {
	switch name {
	case codexSpec.Name:
		_, err := parseCodexAuth(raw)
		return err
	case claudeSpec.Name:
		_, err := parseClaudeAuth(raw)
		return err
	case customSpec.Name:
		_, err := parseCustom(raw)
		return err
	default:
		return errors.New("unknown credential provider")
	}
}

// LockedAccountCredentials is valid only for the duration of the callback
// passed to WithAccountCredentials.
type LockedAccountCredentials struct {
	root *os.Root
	id   string
	ctx  context.Context
}

// WithAccountCredentials serializes account management and credential
// updates (including OAuth refresh) for id across processes.
func WithAccountCredentials(ctx context.Context, dir, id string, fn func(*LockedAccountCredentials) error) error {
	if !store.ValidID(id) {
		return errors.New("invalid credential account ID")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return withCredentialLock(ctx, root, accountLock(id), func() error {
		return fn(&LockedAccountCredentials{root: root, id: id, ctx: ctx})
	})
}

// Check verifies the indexed credential file is locally usable.
func (a *LockedAccountCredentials) Check(name string) error {
	account, file, err := openCredential(a.root, a.id, name)
	if err != nil {
		return err
	}
	defer account.Close()
	raw, err := readPrivate(account, file)
	if err != nil {
		return err
	}
	return validateOperationalCredentials(name, raw)
}

// Write atomically publishes the validated credential bytes.
func (a *LockedAccountCredentials) Write(credentials OperationalCredentials) error {
	return a.write(credentials.name, credentials.raw)
}

func (a *LockedAccountCredentials) write(name string, raw json.RawMessage) error {
	path, err := accountCredentialPath(a.id, name)
	if err != nil {
		return err
	}
	// Never hold the index lock while waiting for an account's OAuth refresh.
	return withCredentialLock(a.ctx, a.root, indexLock, func() error {
		entries, err := migrateCredentialIndex(a.root)
		if err != nil {
			return err
		}
		account, err := credentialDir(a.root, a.id, true)
		if err != nil {
			return err
		}
		defer account.Close()
		if err := writePrivate(account, filepath.Base(path), raw); err != nil {
			return err
		}
		if entry := entries[a.id]; entry.Provider == name && entry.File == path && len(entry.Creds) == 0 {
			// The account directory or index may have been renamed by a
			// previous attempt that failed before syncing the parent.
			return syncDir(a.root)
		}
		entries[a.id] = credentialEntry{Provider: name, File: path}
		return writeIndex(a.root, entries)
	})
}

// Remove deletes only the account's canonical file and index entry. An
// interrupted removal is repeatable; never remove an unrelated directory tree.
func (a *LockedAccountCredentials) Remove(name string) error {
	return withCredentialLock(a.ctx, a.root, indexLock, func() error {
		entries, err := readIndex(a.root)
		if err != nil {
			return err
		}
		entry, indexed := entries[a.id]
		if indexed && entry.Provider != name {
			return errors.New("credential index provider mismatch; resolve before deleting")
		}
		if spec, supported := Get(name); supported {
			if entry.File != "" && entry.File != filepath.Join(a.id, spec.credentialFilename) {
				return errors.New("noncanonical credential path; resolve before deleting")
			}
			account, err := credentialDir(a.root, a.id, false)
			if err == nil {
				defer account.Close()
				if err := account.Remove(spec.credentialFilename); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err := syncDir(account); err != nil {
					return err
				}
				if err := a.root.Remove(a.id); err != nil && !errors.Is(err, syscall.ENOTEMPTY) {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if entry.File != "" {
			return errors.New("unsupported external credential file; archive it and resolve the index before deleting")
		}
		if !indexed {
			return syncDir(a.root)
		}
		delete(entries, a.id)
		return writeIndex(a.root, entries)
	})
}

// ImportCredentials archives the original JSON bytes in the account folder.
// Legacy Claude archives can contain incomplete, non-operational credentials.
func ImportCredentials(ctx context.Context, dir, id, name string, input io.Reader) error {
	if _, err := accountCredentialPath(id, name); err != nil {
		return err
	}
	raw, err := readBounded(input, maxCredentials)
	if err != nil {
		return fmt.Errorf("read import: %w", err)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || len(object) == 0 {
		return errors.New("import must be a non-empty JSON object")
	}
	if name != claudeSpec.Name {
		if err := validateOperationalCredentials(name, raw); err != nil {
			return err
		}
	}
	return WithAccountCredentials(ctx, dir, id, func(a *LockedAccountCredentials) error {
		return a.write(name, raw)
	})
}

// MigrateCredentials extracts embedded legacy records before the scheduler starts.
func MigrateCredentials(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return withCredentialLock(ctx, root, indexLock, func() error {
		_, err := migrateCredentialIndex(root)
		return err
	})
}

func migrateCredentialIndex(root *os.Root) (credentialFile, error) {
	entries, err := readIndex(root)
	if err != nil {
		return nil, err
	}
	changed := false
	for id, entry := range entries {
		if len(entry.Creds) == 0 {
			continue
		}
		if _, supported := Get(entry.Provider); !supported {
			continue // Preserve records we cannot migrate.
		}
		path, err := accountCredentialPath(id, entry.Provider)
		if err != nil {
			return nil, fmt.Errorf("cannot migrate account %q: %w", id, err)
		}
		if entry.File != "" && entry.File != path {
			return nil, fmt.Errorf("conflicting credential path for %s", id)
		}
		if err := migrateCredential(root, id, filepath.Base(path), entry.Creds); err != nil {
			return nil, err
		}
		entry.File, entry.Creds = path, nil
		entries[id] = entry
		changed = true
	}
	if changed {
		return entries, writeIndex(root, entries)
	}
	return entries, nil
}

func migrateCredential(root *os.Root, id, file string, raw []byte) error {
	account, err := credentialDir(root, id, true)
	if err != nil {
		return err
	}
	defer account.Close()
	found, err := readPrivate(account, file)
	if errors.Is(err, os.ErrNotExist) {
		return writePrivate(account, file, raw)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(found, raw) {
		return fmt.Errorf("migration would overwrite %s/%s; resolve the conflict before retrying", id, file)
	}
	return nil
}

func writeIndex(root *os.Root, entries credentialFile) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(root, credentialIndex, append(data, '\n'))
}

// updateCredential serializes reload, refresh, and persistence with imports.
func updateCredential(ctx context.Context, dir, id, name string, update func(json.RawMessage) ([]byte, error)) error {
	// Validate before using the account ID as a lock name.
	if _, err := accountCredentialPath(id, name); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return withCredentialLock(ctx, root, accountLock(id), func() error {
		account, file, err := openCredential(root, id, name)
		if err != nil {
			return err
		}
		defer account.Close()
		raw, err := readPrivate(account, file)
		if err != nil {
			return err
		}
		data, err := update(raw)
		if err != nil || data == nil {
			return err
		}
		return writePrivate(account, file, data)
	})
}

func withCredentialLock(ctx context.Context, root *os.Root, path string, fn func() error) error {
	lock, err := root.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return fn()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func writePrivate(root *os.Root, path string, data []byte) error {
	if len(data) > maxCredentials {
		return errors.New("credential file exceeds size limit")
	}
	tmp := ".credentials-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(root)
}

func syncDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		return nil, errors.New("body exceeds size limit")
	}
	return b, err
}
