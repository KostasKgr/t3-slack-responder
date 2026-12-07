package inbound

import (
	"slices"
	"sync"
	"time"

	"app/internal/core"
)

// queue is the line of conversations waiting for a turn, and the slots that
// turns take. core.Admit decides; the queue keeps the state. A slot is taken
// by every live run the poller sees, whoever started it, and by each turn
// the processor is starting.
type queue struct {
	slots, size int
	live        func() []core.ConversationKey
	ready       func() bool

	mu       sync.Mutex
	line     map[core.ConversationKey]*place
	starting map[core.ConversationKey]bool
	seq      uint64
}

// place is a conversation's place in line.
type place struct {
	since time.Time
	seq   uint64
	// retryAt is when the conversation's message is tried again after a
	// failure; until then the conversations behind it may go first.
	retryAt time.Time
}

// admission is the queue's answer to a conversation that wants a turn.
type admission struct {
	core.Admission
	// Waited reports that the conversation had a place in line.
	Waited bool
	// Since is when it took its place in line.
	Since time.Time
	// Position is its place in line, from 1, when it waits; 0 while the
	// responder is not ready, when nobody takes a place.
	Position int
}

func newQueue(slots, size int, live func() []core.ConversationKey, ready func() bool) *queue {
	if live == nil {
		live = func() []core.ConversationKey { return nil }
	}
	if ready == nil {
		ready = func() bool { return true }
	}

	return &queue{
		slots: max(slots, 1), size: max(size, 0), live: live, ready: ready,
		line: map[core.ConversationKey]*place{}, starting: map[core.ConversationKey]bool{},
	}
}

// admit asks for a turn for the conversation. A conversation that joins the
// line takes its place as of queuedAt, the time its message took a place
// before a restart, or else now. Until the responder is ready, nobody starts
// or takes a place, so the line after a restart starts with the places kept
// from before it. A conversation told to start holds a slot until sent or
// release.
func (q *queue) admit(key core.ConversationKey, queuedAt, now time.Time) admission {
	q.mu.Lock()
	defer q.mu.Unlock()

	ready := q.ready()
	own, inLine := q.line[key]
	in := core.AdmitInput{
		Slots: q.slots, Size: q.size, InUse: q.inUseLocked(key), Ready: ready, InLine: inLine,
		Waiting: len(q.line),
	}
	if inLine {
		in.Waiting--
	}
	for _, k := range q.orderLocked() {
		if k == key {
			break
		}
		if p := q.line[k]; !q.starting[k] && !p.retryAt.After(now) {
			in.Ahead++
		}
	}

	adm := admission{Admission: core.Admit(in), Waited: inLine}
	if inLine {
		adm.Since = own.since
	}

	switch adm.Admission {
	case core.AdmitStart:
		q.starting[key] = true
	case core.AdmitWait:
		if !ready {
			return adm
		}
		if !inLine {
			since := queuedAt
			if since.IsZero() {
				since = now
			}
			q.seq++
			q.line[key] = &place{since: since, seq: q.seq}
			adm.Since = since
		}
		adm.Position = slices.Index(q.orderLocked(), key) + 1
	}

	return adm
}

// sent records that a message went out to the conversation's thread. It
// leaves the line, and the poller now counts its run.
func (q *queue) sent(key core.ConversationKey) {
	q.mu.Lock()
	defer q.mu.Unlock()

	delete(q.starting, key)
	delete(q.line, key)
}

// release gives up the slot of a turn that did not start. The conversation
// keeps its place in line.
func (q *queue) release(key core.ConversationKey) {
	q.mu.Lock()
	defer q.mu.Unlock()

	delete(q.starting, key)
}

// retry records when a conversation in line tries its message again.
func (q *queue) retry(key core.ConversationKey, at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if p, ok := q.line[key]; ok {
		p.retryAt = at
	}
}

// keep drops the conversations that have no pending message left, such as
// one whose message was given up.
func (q *queue) keep(pending map[core.ConversationKey]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for key := range q.line {
		if !pending[key] && !q.starting[key] {
			delete(q.line, key)
		}
	}
}

// inUseLocked counts the slots taken, apart from the conversation's own.
func (q *queue) inUseLocked(except core.ConversationKey) int {
	taken := map[core.ConversationKey]bool{}
	for _, key := range q.live() {
		taken[key] = true
	}
	for key := range q.starting {
		taken[key] = true
	}
	delete(taken, except)

	return len(taken)
}

// orderLocked returns the line, first place first.
func (q *queue) orderLocked() []core.ConversationKey {
	keys := make([]core.ConversationKey, 0, len(q.line))
	for key := range q.line {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b core.ConversationKey) int {
		pa, pb := q.line[a], q.line[b]
		if c := pa.since.Compare(pb.since); c != 0 {
			return c
		}
		return int(pa.seq) - int(pb.seq)
	})

	return keys
}
