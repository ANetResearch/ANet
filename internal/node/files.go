package node

// files.go: the node directory and its private files (3.5.2): node.json, control_token.txt and
// peer.key, each 0600 in a 0700 directory, written atomically (temporary file, sync, rename).

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ANetResearch/ANet/internal/fsperm"
	"github.com/ANetResearch/ANetCore/peerwire"
)

// ensureDir creates <root>/node with mode 0700, narrowing an existing directory of this user.
func ensureDir(l Layout) error {
	if err := os.MkdirAll(l.Root, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(l.Dir(), 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(l.Dir())
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", l.Dir())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(l.Dir(), 0o700)
	}
	return nil
}

// writePrivate replaces path with data, mode 0600: a reader sees the old file or the new one.
func writePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := fsperm.CreateTempPrivate(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = fsperm.ReplaceFile(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// ensureToken creates the node control token when there is none.
func ensureToken(l Layout) error {
	if t, err := ReadToken(l); err == nil && t != "" {
		return nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	return writePrivate(l.TokenPath(), []byte(hex.EncodeToString(raw)+"\n"))
}

// ReadToken reads the node control token (the control API reads it for every request, 3.5.4).
func ReadToken(l Layout) (string, error) {
	b, err := os.ReadFile(l.TokenPath())
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", errors.New("the node control token file is empty")
	}
	return t, nil
}

// encodePeerKey is the bytes of <node>/peer.key for seed and created (peerwire.PeerKeyFile, 3.5.2,
// vector PEERKEY-1).
func encodePeerKey(seed []byte, created uint64) ([]byte, error) {
	return (&peerwire.PeerKeyFile{V: peerwire.PeerKeyFileVersion, Seed: seed, Created: created}).Marshal()
}

// decodePeerKey reads <node>/peer.key strictly (peerwire.UnmarshalPeerKeyFile: the closed key
// space, version 1, a 32-byte seed, canonical bytes, at most 64 bytes).
func decodePeerKey(b []byte) (ed25519.PrivateKey, uint64, error) {
	f, err := peerwire.UnmarshalPeerKeyFile(b)
	if err != nil {
		return nil, 0, fmt.Errorf("peer.key: %w", err)
	}
	return f.PrivateKey(), f.Created, nil
}

// ensurePeerKey writes a fresh peer key when there is none (3.5.6 step 3: there was no device key
// before 0.4.0) and returns the key.
func ensurePeerKey(l Layout) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(l.PeerKeyPath())
	if err == nil {
		k, _, err := decodePeerKey(b)
		return k, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := peerwire.NewPeerKeyFile(rand.Reader, uint64(time.Now().UnixMilli()))
	if err != nil {
		return nil, err
	}
	out, err := f.Marshal()
	if err != nil {
		return nil, err
	}
	if err := writePrivate(l.PeerKeyPath(), out); err != nil {
		return nil, err
	}
	return f.PrivateKey(), nil
}
