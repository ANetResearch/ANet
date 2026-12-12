package hubpool

// queue.go: the persistent publication queue of each standby hub of an identity (3.3.4, SR-11):
// key sets, KEL events and revocations go to every mailbox hub and are retried until each hub
// accepts them (<data>/hubq/<hub AID>.cbor). Until a standby has confirmed a revocation, the
// node refuses at step 0 every envelope from that standby under the revoked capability
// (revocationPending; counter cap-revoked-pending-standby).
//
// The home hub is not queued here: the daemon publishes to it itself, with its own persistent
// retries (the key ring's publication, revocations in the store's unpushed list, kel:push).

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// queueItem is one queued publication.
type queueItem struct {
	Kind   uint8    `cbor:"1,keyasint"`
	Body   []byte   `cbor:"2,keyasint,omitempty"`
	CapIDs [][]byte `cbor:"3,keyasint,omitempty"`
	Added  int64    `cbor:"4,keyasint"`
}

// queueFile is the file of one queue.
type queueFile struct {
	V     uint8       `cbor:"1,keyasint"`
	Hub   string      `cbor:"2,keyasint"`
	Items []queueItem `cbor:"3,keyasint"`
}

// queue is one standby hub's queue for one identity.
type queue struct {
	hubAID   string
	hubKey   string
	path     string
	items    []queueItem
	failures int
	retryAt  time.Time
}

// maxQueueItems bounds a queue (revocations merge into one item, key sets and KELs replace).
const maxQueueItems = 64

// queuePath is <data>/hubq/<hub AID>.cbor.
func (m *member) queuePath(hubAID string) string {
	d := m.id.QueueDir()
	if d == "" || strings.ContainsAny(hubAID, `/\`) || hubAID == "" {
		return ""
	}
	return filepath.Join(d, hubAID+".cbor")
}

// loadQueues reads the queues of the identity's directory.
func (m *member) loadQueues() error {
	d := m.id.QueueDir()
	if d == "" {
		return nil
	}
	ents, err := os.ReadDir(d)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".cbor") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, name))
		if err != nil {
			continue
		}
		var qf queueFile
		if cbor.Unmarshal(b, &qf) != nil || qf.Hub+".cbor" != name {
			continue
		}
		m.queues[qf.Hub] = &queue{hubAID: qf.Hub, path: filepath.Join(d, name), items: qf.Items}
	}
	return nil
}

// saveLocked writes q (0600, atomically); an empty queue's file is removed.
func (q *queue) saveLocked() error {
	if q.path == "" {
		return nil
	}
	if len(q.items) == 0 {
		err := os.Remove(q.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(q.path), 0o700); err != nil {
		return err
	}
	b, err := cbor.Marshal(queueFile{V: 1, Hub: q.hubAID, Items: q.items})
	if err != nil {
		return err
	}
	tmp := q.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, q.path)
}

// publish queues pub for every standby hub of the identity.
func (m *member) publish(pub nodesvc.Publication) error {
	if pub.Kind < nodesvc.PublishKeys || pub.Kind > nodesvc.PublishRevocations {
		return errors.New("hubpool: unknown publication")
	}
	now := m.p.now().UnixMilli()
	var errs []error
	m.mu.Lock()
	for _, sb := range m.standbys {
		q := m.queues[sb.aid]
		if q == nil {
			q = &queue{hubAID: sb.aid, path: m.queuePath(sb.aid)}
			m.queues[sb.aid] = q
		}
		q.hubKey = sb.key
		q.add(pub, now)
		q.retryAt = time.Time{}
		if err := q.saveLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	m.mu.Unlock()
	m.wakeStandby()
	return errors.Join(errs...)
}

// add merges pub into the queue: a key set or a KEL replaces a queued one of its kind (only the
// newest matters), revocations are merged into one item.
func (q *queue) add(pub nodesvc.Publication, now int64) {
	kind := uint8(pub.Kind)
	for i := range q.items {
		if q.items[i].Kind != kind {
			continue
		}
		if pub.Kind == nodesvc.PublishRevocations {
			for _, id := range pub.CapIDs {
				if !containsID(q.items[i].CapIDs, id) && len(q.items[i].CapIDs) < hubapi.MailboxRevokeMaxIDs {
					q.items[i].CapIDs = append(q.items[i].CapIDs, append([]byte(nil), id...))
				}
			}
		} else {
			q.items[i].Body = append([]byte(nil), pub.Body...)
			q.items[i].Added = now
		}
		return
	}
	if len(q.items) >= maxQueueItems {
		return
	}
	it := queueItem{Kind: kind, Body: append([]byte(nil), pub.Body...), Added: now}
	for _, id := range pub.CapIDs {
		it.CapIDs = append(it.CapIDs, append([]byte(nil), id...))
	}
	q.items = append(q.items, it)
}

func containsID(ids [][]byte, id []byte) bool {
	for _, x := range ids {
		if bytes.Equal(x, id) {
			return true
		}
	}
	return false
}

// done removes what was sent: the item, unless a newer publication of its kind replaced it
// meanwhile; for revocations, the capability ids that were sent.
func (q *queue) done(sent queueItem) {
	for i := range q.items {
		it := &q.items[i]
		if it.Kind != sent.Kind {
			continue
		}
		if it.Kind == uint8(nodesvc.PublishRevocations) {
			kept := make([][]byte, 0, len(it.CapIDs))
			for _, id := range it.CapIDs {
				if !containsID(sent.CapIDs, id) {
					kept = append(kept, id)
				}
			}
			it.CapIDs = kept
			if len(kept) > 0 {
				return
			}
		} else if !bytes.Equal(it.Body, sent.Body) {
			return
		}
		q.items = append(q.items[:i], q.items[i+1:]...)
		return
	}
}

// revocationPending reports whether a revocation of capID waits in the queue of the standby hub
// hubAID.
func (m *member) revocationPending(hubAID string, capID []byte) bool {
	if capID == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.queues[hubAID]
	if q == nil {
		return false
	}
	for _, it := range q.items {
		if it.Kind == uint8(nodesvc.PublishRevocations) && containsID(it.CapIDs, capID) {
			return true
		}
	}
	return false
}

// queueStep sends the head of every queue that is due and says how long until the next is due.
// Queues of hubs that are no longer standbys are dropped.
func (m *member) queueStep(now time.Time) time.Duration {
	wait := time.Hour
	m.mu.Lock()
	current := map[string]string{}
	for _, sb := range m.standbys {
		current[sb.aid] = sb.key
	}
	var due []*queue
	for aid, q := range m.queues {
		key, ok := current[aid]
		if !ok {
			q.items = nil
			_ = q.saveLocked()
			delete(m.queues, aid)
			continue
		}
		q.hubKey = key
		if len(q.items) == 0 {
			continue
		}
		if !now.Before(q.retryAt) {
			due = append(due, q)
		} else if d := q.retryAt.Sub(now); d < wait {
			wait = d
		}
	}
	m.mu.Unlock()
	for _, q := range due {
		for {
			m.mu.Lock()
			if len(q.items) == 0 {
				m.mu.Unlock()
				break
			}
			it := q.items[0]
			it.Body = append([]byte(nil), it.Body...)
			it.CapIDs = append([][]byte(nil), it.CapIDs...)
			m.mu.Unlock()
			err := m.sendQueued(q, it)
			m.mu.Lock()
			permanent := err != nil && isPermanent(err)
			if err == nil || permanent {
				q.done(it)
				q.failures = 0
				_ = q.saveLocked()
				if permanent {
					m.p.cnt.inc(cntQueueDropped)
					m.p.logf("hubpool: %s: %s refused a publication for good (%d %s)", m.name, hostOf(q.hubKey), statusOf(err), reasonOf(err))
				} else {
					m.p.cnt.inc(cntQueueDone)
				}
				m.mu.Unlock()
				continue
			}
			steps := m.p.timing.QueueSteps
			d := jitter(steps[min(q.failures, len(steps)-1)], 0.25)
			q.failures++
			q.retryAt = now.Add(d)
			m.mu.Unlock()
			if d < wait {
				wait = d
			}
			break
		}
	}
	return wait
}

// isPermanent: a refusal that a retry does not change (a 4xx other than 408 and 429).
func isPermanent(err error) bool {
	s := statusOf(err)
	return s >= 400 && s < 500 && s != http.StatusRequestTimeout && s != http.StatusTooManyRequests && s != http.StatusUnauthorized
}

// sendQueued sends one queued publication to its hub.
func (m *member) sendQueued(q *queue, it queueItem) error {
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()
	var err error
	switch nodesvc.PublicationKind(it.Kind) {
	case nodesvc.PublishKeys:
		_, err = m.p.httpc.signedRaw(ctx, m.id, q.hubKey, q.hubAID, relayauth.ActionKeys, http.MethodPost,
			"/agents/"+url.PathEscape(m.aid)+"/keys", it.Body, nil)
	case nodesvc.PublishKEL:
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(q.hubKey, "/")+hubapi.KELPushPath, bytes.NewReader(it.Body))
		if rerr != nil {
			return rerr
		}
		req.Header.Set("Content-Type", "application/json")
		var rep reply
		rep, err = m.p.httpc.transmit(req, hubapi.KELPushPath, m.aid, q.hubAID)
		if err == nil && (rep.Status < 200 || rep.Status >= 300) {
			err = &replyError{route: hubapi.KELPushPath, rep: rep}
		}
	case nodesvc.PublishRevocations:
		body := hubapi.MailboxRevokeRequest{CapIDs: make([]string, len(it.CapIDs))}
		for i, id := range it.CapIDs {
			body.CapIDs[i] = hubapi.B64(id)
		}
		_, err = m.p.httpc.signed(ctx, m.id, q.hubKey, q.hubAID, relayauth.ActionRevoke, http.MethodPost, hubapi.MailboxRevokePath, body, nil)
	default:
		return &replyError{route: "queue", rep: reply{Status: 400, Reason: "unknown publication"}}
	}
	if h := m.p.hubByKey(q.hubKey); h != nil {
		h.https(err == nil || statusOf(err) != 0)
	}
	return err
}
