package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func openCredential(root *os.Root, id, name string) (*os.Root, string, error) {
	path, err := accountCredentialPath(id, name)
	if err != nil {
		return nil, "", err
	}
	entries, err := readIndex(root)
	if err != nil {
		return nil, "", err
	}
	entry, ok := entries[id]
	if !ok {
		return nil, "", errors.New("credentials missing; use awsched import-credentials")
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

// ImportCredentials saves the provider's original JSON bytes in its account folder.
func ImportCredentials(ctx context.Context, dir, id, name string, input io.Reader) error {
	path, err := accountCredentialPath(id, name)
	if err != nil {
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
	switch name {
	case codexSpec.Name:
		if _, err := parseCodexAuth(raw); err != nil {
			return err
		}
	case customSpec.Name:
		if _, err := parseCustom(raw); err != nil {
			return err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Never hold the index lock while waiting for an account's OAuth refresh.
	return withCredentialLock(ctx, root, accountLock(id), func() error {
		return withCredentialLock(ctx, root, indexLock, func() error {
			entries, err := migrateCredentialIndex(root)
			if err != nil {
				return err
			}
			account, err := credentialDir(root, id, true)
			if err != nil {
				return err
			}
			defer account.Close()
			if err := writePrivate(account, filepath.Base(path), raw); err != nil {
				return err
			}
			if entry := entries[id]; entry.Provider == name && entry.File == path && len(entry.Creds) == 0 {
				return nil
			}
			entries[id] = credentialEntry{Provider: name, File: path}
			return writeIndex(root, entries)
		})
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
