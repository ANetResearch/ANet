package hubpool

// queue.go: the persistent publication queue of each standby hub of an identity (3.3.4, SR-11):
// key sets, KEL events and revocations go to every mailbox hub and are retried until each hub
// accepts them (<data>/hubq/<hub AID>.json). Until a standby has confirmed a revocation, the
// node refuses at step 0 every envelope from that standby under the revoked capability
// (revocationPending; counter cap-revoked-pending-standby).
//
// The home hub is not queued here: the daemon publishes to it itself, with its own persistent
// retries (the key ring's publication, revocations in the store's unpushed list, kel:push).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ANetResearch/ANetCore/relayauth"

	"github.com/ANetResearch/ANet/internal/hubapi"
	"github.com/ANetResearch/ANet/internal/nodesvc"
)

// queueItem is one queued publication.
type queueItem struct {
	Kind   uint8    `json:"kind"`
	Body   []byte   `json:"body,omitempty"`
	CapIDs [][]byte `json:"cap_ids,omitempty"`
	Added  int64    `json:"added"`
	// Refused is the standby's last permanent refusal of a revocation ("<status> <reason>"),
	// "" while none: the revocation stays queued and pending (anet doctor reports it).
	Refused string `json:"refused,omitempty"`
}

// queueFile is the file of one queue.
type queueFile struct {
	V     uint8       `json:"v"`
	Hub   string      `json:"hub"`
	Items []queueItem `json:"items"`
}

// queue is one standby hub's queue for one identity.
type queue struct {
	hubAID   string
	hubKey   string
	path     string
	items    []queueItem
	failures int
	retryAt  time.Time
	// refusedRetryAt is when the revocations the hub refused are tried again; until then the
	// items behind them are sent (review R-3).
	refusedRetryAt time.Time
}

// nextItem is the index of the item to send now: the first one, passing over refused
// revocations until their retry time; -1 when none is due.
func (q *queue) nextItem(now time.Time) int {
	for i, it := range q.items {
		if it.Refused != "" && now.Before(q.refusedRetryAt) {
			continue
		}
		return i
	}
	return -1
}

// maxQueueItems bounds a queue (revocations merge into one item, key sets and KELs replace).
const maxQueueItems = 64

// queuePath is <data>/hubq/<hub AID>.json.
func (m *member) queuePath(hubAID string) string {
	d := m.id.QueueDir()
	if d == "" || strings.ContainsAny(hubAID, `/\`) || hubAID == "" {
		return ""
	}
	return filepath.Join(d, hubAID+".json")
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
		if !strings.HasSuffix(name, ".json") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, name))
		if err != nil {
			continue
		}
		var qf queueFile
		if json.Unmarshal(b, &qf) != nil || qf.Hub+".json" != name {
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
	b, err := json.Marshal(queueFile{V: 1, Hub: q.hubAID, Items: q.items})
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
	targets := slices.Clone(m.standbys)
	if pub.Kind == nodesvc.PublishRevocations {
		// A hub a leave is still owed to stays subscribed, so it takes the revocations too
		// (review R-4).
		for _, l := range m.owedLeaves {
			targets = append(targets, l.sb)
		}
	}
	for _, sb := range targets {
		q := m.queues[sb.aid]
		if q == nil {
			q = &queue{hubAID: sb.aid, path: m.queuePath(sb.aid)}
			m.queues[sb.aid] = q
		}
		q.hubKey = sb.key
		if err := q.add(pub, now); err != nil {
			errs = append(errs, err)
		}
		q.retryAt = time.Time{}
		if err := q.saveLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	m.mu.Unlock()
	if pub.Kind == nodesvc.PublishKEL {
		m.repostAfterKeyEvent()
	}
	m.wakeStandby()
	return errors.Join(errs...)
}

// publishTo queues pub for the one standby sb (publish queues for every standby).
func (m *member) publishTo(sb standbyHub, pub nodesvc.Publication) error {
	now := m.p.now().UnixMilli()
	m.mu.Lock()
	q := m.queues[sb.aid]
	if q == nil {
		q = &queue{hubAID: sb.aid, path: m.queuePath(sb.aid)}
		m.queues[sb.aid] = q
	}
	q.hubKey = sb.key
	err := q.add(pub, now)
	q.retryAt = time.Time{}
	err = errors.Join(err, q.saveLocked())
	m.mu.Unlock()
	m.wakeStandby()
	return err
}

// add merges pub into the queue: a key set or a KEL replaces a queued one of its kind (only the
// newest matters), revocations are merged into one item.
// errQueueFull: the queue holds maxQueueItems items; the publication was not queued.
var errQueueFull = errors.New("hubpool: the publication queue of a standby hub is full")

func (q *queue) add(pub nodesvc.Publication, now int64) error {
	kind := uint8(pub.Kind)
	if pub.Kind == nodesvc.PublishRevocations {
		// Merged into the revocation items, each at most MailboxRevokeMaxIDs ids; a new item
		// takes what the last one cannot.
		var rest [][]byte
		for _, id := range pub.CapIDs {
			if !q.holdsRevocation(id) {
				rest = append(rest, id)
			}
		}
		for i := range q.items {
			if q.items[i].Kind != kind {
				continue
			}
			for len(rest) > 0 && len(q.items[i].CapIDs) < hubapi.MailboxRevokeMaxIDs {
				q.items[i].CapIDs = append(q.items[i].CapIDs, append([]byte(nil), rest[0]...))
				rest = rest[1:]
			}
		}
		for len(rest) > 0 {
			if len(q.items) >= maxQueueItems {
				return errQueueFull
			}
			n := min(len(rest), hubapi.MailboxRevokeMaxIDs)
			it := queueItem{Kind: kind, Added: now}
			for _, id := range rest[:n] {
				it.CapIDs = append(it.CapIDs, append([]byte(nil), id...))
			}
			q.items = append(q.items, it)
			rest = rest[n:]
		}
		return nil
	}
	for i := range q.items {
		if q.items[i].Kind == kind {
			q.items[i].Body = append([]byte(nil), pub.Body...)
			q.items[i].Added = now
			q.items[i].Refused = ""
			return nil
		}
	}
	if len(q.items) >= maxQueueItems {
		return errQueueFull
	}
	q.items = append(q.items, queueItem{Kind: kind, Body: append([]byte(nil), pub.Body...), Added: now})
	return nil
}

// holdsRevocation reports whether a revocation of id is queued.
func (q *queue) holdsRevocation(id []byte) bool {
	for _, it := range q.items {
		if it.Kind == uint8(nodesvc.PublishRevocations) && containsID(it.CapIDs, id) {
			return true
		}
	}
	return false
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
	if sent.Kind == uint8(nodesvc.PublishRevocations) {
		kept := q.items[:0]
		for _, it := range q.items {
			if it.Kind == sent.Kind {
				ids := make([][]byte, 0, len(it.CapIDs))
				for _, id := range it.CapIDs {
					if !containsID(sent.CapIDs, id) {
						ids = append(ids, id)
					}
				}
				if len(ids) == 0 {
					continue
				}
				it.CapIDs = ids
			}
			kept = append(kept, it)
		}
		q.items = kept
		return
	}
	for i := range q.items {
		it := &q.items[i]
		if it.Kind != sent.Kind {
			continue
		}
		if !bytes.Equal(it.Body, sent.Body) {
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
	return q != nil && q.holdsRevocation(capID)
}

// queueStep sends the head of every queue that is due and says how long until the next is due.
// A queue is dropped only when a usable roster is held and its hub is not a standby of the
// identity any more; without one (a first start, a raised key epoch, an expired roster) every
// queue is kept, unsent, and still answers revocationPending (review M-2).
func (m *member) queueStep(now time.Time) time.Duration {
	wait := time.Hour
	usable := false
	if rs := m.p.rosterState(); rs != nil {
		usable = rs.current() != nil
	}
	m.mu.Lock()
	current := map[string]string{}
	for _, sb := range m.standbys {
		current[sb.aid] = sb.key
	}
	for k, l := range m.owedLeaves {
		current[l.sb.aid] = k // still subscribed until the leave succeeds (review R-4)
	}
	var due []*queue
	for aid, q := range m.queues {
		key, ok := current[aid]
		if !ok {
			if usable {
				q.items = nil
				_ = q.saveLocked()
				delete(m.queues, aid)
			}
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
			i := q.nextItem(now)
			if i < 0 {
				if len(q.items) > 0 {
					if d := q.refusedRetryAt.Sub(now); d < wait {
						wait = max(d, 0)
					}
				}
				m.mu.Unlock()
				break
			}
			it := q.items[i]
			it.Body = append([]byte(nil), it.Body...)
			it.CapIDs = append([][]byte(nil), it.CapIDs...)
			m.mu.Unlock()
			err := m.sendQueued(q, it)
			if err != nil && it.Kind == uint8(nodesvc.PublishKEL) && reasonOf(err) == "unknown_aid" {
				// (rev 5) A standby answers kel:push with unknown_aid for every AID not
				// registered there, also when it took the extension into the standby row: done.
				// The re-posted registration confirms the extension (3.3.4).
				err = nil
			}
			m.mu.Lock()
			permanent := err != nil && isPermanent(err)
			revocation := it.Kind == uint8(nodesvc.PublishRevocations)
			if err == nil || permanent && !revocation {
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
			if permanent {
				// A revocation stays pending until the standby confirms it (3.3.4, SR-11):
				// its refusal keeps the step-0 refusal on, is recorded in the queue file for
				// anet doctor, and is retried at the longest interval (review M-1).
				// The items behind it are sent meanwhile (review R-3).
				if i < len(q.items) && q.items[i].Kind == it.Kind {
					if q.items[i].Refused == "" {
						m.p.logf("hubpool: %s: %s refused a revocation (%d %s); envelopes it hands over under the revoked capabilities stay refused",
							m.name, hostOf(q.hubKey), statusOf(err), reasonOf(err))
					}
					q.items[i].Refused = strconv.Itoa(statusOf(err)) + " " + reasonOf(err)
					_ = q.saveLocked()
				}
				m.p.cnt.inc(cntQueueRevokeRefused)
				q.refusedRetryAt = now.Add(jitter(steps[len(steps)-1], 0.25))
				m.mu.Unlock()
				continue
			}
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
		h.https(exchangeOK(err))
	}
	return err
}

// QueueRefusals reads the queue files in dir (an identity's <data>/hubq) and names each standby
// hub (by AID) that refused a revocation still pending there, with its refusal.
func QueueRefusals(dir string) (map[string]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || name == standbyFile {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var qf queueFile
		if json.Unmarshal(b, &qf) != nil || qf.Hub == "" {
			continue
		}
		for _, it := range qf.Items {
			if it.Kind == uint8(nodesvc.PublishRevocations) && it.Refused != "" && len(it.CapIDs) > 0 {
				out[qf.Hub] = it.Refused
			}
		}
	}
	return out, nil
}
