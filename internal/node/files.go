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

	"github.com/ANetResearch/ANetCore/coredet"

	"github.com/ANetResearch/ANet/internal/fsperm"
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

// peerKeyFile is <node>/peer.key: CoreDet {1: v = 1, 2: seed bstr 32, 3: created uint ms}
// (3.5.2, vector PEERKEY-1).
type peerKeyFile struct {
	V       uint64 `cbor:"1,keyasint"`
	Seed    []byte `cbor:"2,keyasint"`
	Created uint64 `cbor:"3,keyasint"`
}

// encodePeerKey is the file's bytes for seed and created.
func encodePeerKey(seed []byte, created uint64) ([]byte, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("peer key seed is %d bytes; want %d", len(seed), ed25519.SeedSize)
	}
	return coredet.Marshal(peerKeyFile{V: 1, Seed: seed, Created: created})
}

// decodePeerKey reads the file's bytes strictly: the closed key space, version 1, a 32-byte seed,
// and canonical bytes.
func decodePeerKey(b []byte) (ed25519.PrivateKey, uint64, error) {
	var f peerKeyFile
	if err := coredet.UnmarshalStrict(b, &f); err != nil {
		return nil, 0, fmt.Errorf("peer.key: %w", err)
	}
	if f.V != 1 {
		return nil, 0, fmt.Errorf("peer.key: version %d; this anet reads version 1", f.V)
	}
	if len(f.Seed) != ed25519.SeedSize {
		return nil, 0, fmt.Errorf("peer.key: seed of %d bytes", len(f.Seed))
	}
	again, err := encodePeerKey(f.Seed, f.Created)
	if err != nil || string(again) != string(b) {
		return nil, 0, errors.New("peer.key: not canonical CoreDet")
	}
	return ed25519.NewKeyFromSeed(f.Seed), f.Created, nil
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
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	out, err := encodePeerKey(seed, uint64(time.Now().UnixMilli()))
	if err != nil {
		return nil, err
	}
	if err := writePrivate(l.PeerKeyPath(), out); err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
