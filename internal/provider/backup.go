package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"awsched/internal/store"
)

// CopyBackupCredentials copies only the index and canonical account files to
// an empty staging area. It hashes their paths and exact contents in a stable
// order. The index may include legacy inline or not-yet-registered accounts.
func CopyBackupCredentials(src, dst *os.Root, db *store.Store) (string, error) {
	h := sha256.New()
	entries := make(credentialFile)
	index, err := readPrivate(src, credentialIndex)
	if err == nil {
		if json.Unmarshal(index, &entries) != nil || entries == nil {
			return "", errors.New("invalid credentials.json")
		}
		for id, entry := range entries {
			if !store.ValidID(id) || entry.Provider == "" || (entry.File == "" && len(entry.Creds) == 0) {
				return "", errors.New("invalid credential index entry")
			}
		}
		if err := writePrivate(dst, credentialIndex, index); err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(index), credentialIndex)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	accounts, err := db.ListAccounts()
	if err != nil {
		return "", errors.New("cannot read backup accounts")
	}
	for _, a := range accounts {
		if entry, ok := entries[a.ID]; ok {
			if entry.Provider != a.Provider {
				return "", errors.New("credential index and account providers disagree")
			}
			continue
		}
		pending, err := db.AccountPending(a.ID)
		if err != nil || !pending {
			return "", errors.New("registered account missing from credentials.json")
		}
		// An add can stop after writing the file but before publishing the
		// index. Include that file if present, without changing the index.
		entries[a.ID] = credentialEntry{Provider: a.Provider}
	}
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[id]
		if _, known := Get(entry.Provider); !known && len(entry.Creds) != 0 && entry.File == "" {
			continue // Unsupported legacy providers remain inline.
		}
		path, err := accountCredentialPath(id, entry.Provider)
		if err != nil || (entry.File != "" && entry.File != path) {
			return "", errors.New("invalid credential path or provider in backup")
		}
		file := filepath.Base(path)
		raw, err := backupCredential(src, id, file)
		if errors.Is(err, os.ErrNotExist) && entry.File == "" {
			continue // Pending registration or unextracted legacy credentials.
		}
		if err != nil {
			return "", err
		}
		if !json.Valid(raw) || bytes.TrimSpace(raw)[0] != '{' {
			return "", errors.New("invalid credential JSON in backup")
		}
		account, err := credentialDir(dst, id, true)
		if err != nil {
			return "", err
		}
		err = writePrivate(account, file, raw)
		account.Close()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(raw), path)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func backupCredential(root *os.Root, id, file string) ([]byte, error) {
	account, err := credentialDir(root, id, false)
	if err != nil {
		return nil, err
	}
	defer account.Close()
	return readPrivate(account, file)
}
