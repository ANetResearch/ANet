package peerlink

// pathcache.go: the direct-path cache of 4.4.2 step 5, <home>/node/paths.cbor. Per remote endpoint
// it holds the last selected direct address, when it was selected and its RTT; a dial adds that one
// address to the relay-first dial when it was selected within the last 10 minutes and still passes
// the address rules. At most 1,000 entries; entries older than 24 h are dropped. The file never
// leaves the node and holds no AID.

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ANetResearch/ANetCore/coredet"
	"github.com/ANetResearch/ANetCore/seal"

	"github.com/ANetResearch/ANet/internal/fsperm"
)

// Path cache bounds.
const (
	PathCacheMax    = 1000
	PathCacheMaxAge = 24 * time.Hour
	// PathCacheFresh is how recent a direct path must be for a dial to add it (4.4.2 step 2).
	PathCacheFresh = 10 * time.Minute
	// maxPathCacheBytes bounds the file read at start.
	maxPathCacheBytes = 128 << 10
)

// pathCacheFile is the CoreDet encoding of paths.cbor: {1: v = 1, 2: [entry, ...]} with the entries
// in increasing endpoint order.
type pathCacheFile struct {
	V       uint64           `cbor:"1,keyasint"`
	Entries []pathCacheEntry `cbor:"2,keyasint"`
}

// pathCacheEntry is {1: endpoint bstr 32, 2: addr bstr (6 or 18 bytes, as PeerCred key 4),
// 3: at uint ms, 4: rtt_ms uint}.
type pathCacheEntry struct {
	ID    []byte `cbor:"1,keyasint"`
	Addr  []byte `cbor:"2,keyasint"`
	At    uint64 `cbor:"3,keyasint"`
	RTTMS uint64 `cbor:"4,keyasint"`
}

type pathEntry struct {
	addr netip.AddrPort
	at   time.Time
	rtt  time.Duration
}

// pathCache is the in-memory cache and its file.
type pathCache struct {
	mu    sync.Mutex
	path  string
	m     map[EndpointID]pathEntry
	dirty bool
}

func newPathCache(path string, now time.Time) *pathCache {
	c := &pathCache{path: path, m: map[EndpointID]pathEntry{}}
	if path != "" {
		c.load(now)
	}
	return c
}

func (c *pathCache) load(now time.Time) {
	b, err := os.ReadFile(c.path)
	if err != nil || len(b) > maxPathCacheBytes {
		return
	}
	var f pathCacheFile
	if coredet.UnmarshalStrict(b, &f) != nil || f.V != 1 {
		return // a damaged cache is no cache
	}
	for _, e := range f.Entries {
		if len(e.ID) != 32 {
			continue
		}
		ap, err := seal.DecodeDirect(e.Addr)
		if err != nil {
			continue
		}
		at := time.UnixMilli(int64(e.At))
		if now.Sub(at) > PathCacheMaxAge {
			continue
		}
		var id EndpointID
		copy(id[:], e.ID)
		c.m[id] = pathEntry{addr: ap, at: at, rtt: time.Duration(e.RTTMS) * time.Millisecond}
	}
}

// note records a selected direct path.
func (c *pathCache) note(id EndpointID, addr netip.AddrPort, rtt time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[id] = pathEntry{addr: addr, at: now, rtt: rtt}
	c.dirty = true
	if len(c.m) > PathCacheMax {
		c.evictLocked()
	}
}

// evictLocked drops the oldest entries down to PathCacheMax.
func (c *pathCache) evictLocked() {
	type kv struct {
		id EndpointID
		at time.Time
	}
	all := make([]kv, 0, len(c.m))
	for id, e := range c.m {
		all = append(all, kv{id, e.at})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, e := range all[:len(all)-PathCacheMax] {
		delete(c.m, e.id)
	}
}

// fresh returns the cached direct address of id when it was selected within PathCacheFresh.
func (c *pathCache) fresh(id EndpointID, now time.Time) (netip.AddrPort, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	if !ok || now.Sub(e.at) > PathCacheFresh || now.Before(e.at.Add(-time.Minute)) {
		return netip.AddrPort{}, false
	}
	return e.addr, true
}

// encode returns the file bytes, dropping entries older than PathCacheMaxAge.
func (c *pathCache) encode(now time.Time) ([]byte, error) {
	c.mu.Lock()
	f := pathCacheFile{V: 1, Entries: []pathCacheEntry{}}
	for id, e := range c.m {
		if now.Sub(e.at) > PathCacheMaxAge {
			delete(c.m, id)
			continue
		}
		a, err := seal.EncodeDirect(e.addr)
		if err != nil {
			continue
		}
		f.Entries = append(f.Entries, pathCacheEntry{ID: bytes.Clone(id[:]), Addr: a, At: uint64(e.at.UnixMilli()),
			RTTMS: uint64(e.rtt.Milliseconds())})
	}
	c.dirty = false
	c.mu.Unlock()
	sort.Slice(f.Entries, func(i, j int) bool { return bytes.Compare(f.Entries[i].ID, f.Entries[j].ID) < 0 })
	return coredet.Marshal(&f)
}

// flush writes the file when it changed since the last write.
func (c *pathCache) flush(now time.Time) error {
	if c.path == "" {
		return nil
	}
	c.mu.Lock()
	dirty := c.dirty
	c.mu.Unlock()
	if !dirty {
		return nil
	}
	b, err := c.encode(now)
	if err != nil {
		return err
	}
	return writeFileAtomic(c.path, b)
}

// writeFileAtomic replaces path with data (mode 0600, owner only on Windows): a reader sees the
// old or the new file.
func writeFileAtomic(path string, data []byte) error {
	f, err := fsperm.CreateTempPrivate(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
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
	}
	return err
}
