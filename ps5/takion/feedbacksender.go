// Ported from chiaki-ng lib/src/feedbacksender.c (AGPL-3.0).

package takion

import (
	"log/slog"
	"sync"
	"time"
)

const (
	feedbackStateTimeoutMax     = 200 * time.Millisecond // longest wait between two feedback states
	feedbackHistoryBufferSize   = 0x10
	feedbackHistoryResendEvents = 8    // the most recent events repeated in every history packet
	feedbackHistoryPacketQueue  = 0x40 // CHIAKI_FEEDBACK_HISTORY_PACKET_QUEUE_SIZE
)

// feedbackHistoryTail are the repeats of the newest history packet while nothing new comes, counted from when it was
// first sent. History packets go once over UDP without acknowledgement: if the one with the last change (typically a
// release) is lost, the repeats are what keeps a button from staying held.
var feedbackHistoryTail = [...]time.Duration{
	20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond,
}

// feedbackTransport sends the two kinds of feedback packets.
type feedbackTransport interface {
	sendFeedbackState(seqNum uint16, state *ControllerState) error
	sendFeedbackHistory(seqNum uint16, eventCount uint8, payload []byte) error
}

type historyPacket struct {
	payload    []byte
	eventCount uint8
	seqNum     uint16
}

// feedbackSender sends the controller state to the console (chiaki ChiakiFeedbackSender): a feedback state when the
// sticks or motion change and at least every 200 ms, and for every button or touch event a history packet that
// carries it and up to eight earlier ones. Every event takes the next history sequence number and a packet carries
// the number of its newest event, so the console applies each event once.
type feedbackSender struct {
	log *slog.Logger
	tr  feedbackTransport
	now func() time.Time

	mu           sync.Mutex
	stateSeqNum  uint16
	historySeq   uint16 // the number the next event takes
	history      *historyBuffer
	historyDirty bool
	queue        []historyPacket // FIFO of history packets to send
	last         historyPacket   // the newest packet sent, for the tail repeats
	lastSent     time.Time
	tailResends  int
	statePrev    ControllerState // what the last feedback state carried
	historyPrev  ControllerState // what the history has recorded
	state        ControllerState
	changed      bool
	stopped      bool

	wake chan struct{}
	done chan struct{}
}

func newFeedbackSender(log *slog.Logger, tr feedbackTransport) *feedbackSender {
	idle := IdleControllerState()
	return &feedbackSender{
		log:         log,
		tr:          tr,
		now:         time.Now,
		history:     newHistoryBuffer(feedbackHistoryBufferSize),
		tailResends: len(feedbackHistoryTail),
		statePrev:   idle,
		historyPrev: idle,
		state:       idle,
		wake:        make(chan struct{}, 1),
		done:        make(chan struct{}),
	}
}

func (f *feedbackSender) start() { go f.run() }

func (f *feedbackSender) stop() {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	f.signal()
	<-f.done
}

func (f *feedbackSender) signal() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// controllerState returns the state the sender has now.
func (f *feedbackSender) controllerState() ControllerState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// setControllerState records the change to the new state as history events and wakes the sender
// (chiaki_feedback_sender_set_controller_state).
func (f *feedbackSender) setControllerState(s ControllerState) {
	f.update(func(st *ControllerState) { *st = s })
}

// update changes the state under the sender's lock, so that changes from several goroutines do not undo each other.
func (f *feedbackSender) update(change func(st *ControllerState)) {
	f.mu.Lock()
	s := f.state
	change(&s)
	if f.state.Equal(&s) {
		f.mu.Unlock()
		return
	}
	f.state = s
	f.history.recordState(&f.historyPrev, &f.state, f.historyEventPushed)
	f.historyPrev = f.state
	f.changed = true
	f.mu.Unlock()
	f.signal()
}

// historyEventPushed queues a packet for the event just pushed (feedback_sender_history_event_pushed).
func (f *feedbackSender) historyEventPushed() {
	f.historySeq++
	f.historyDirty = true
	f.flushHistoryLocked()
}

// flushHistoryLocked queues the history buffer as a packet and trims the buffer to the events every packet repeats
// (feedback_sender_flush_history_locked).
func (f *feedbackSender) flushHistoryLocked() {
	if !f.historyDirty {
		return
	}
	p := historyPacket{
		payload:    f.history.format(), // at most 16 events of 5 bytes: always fits chiaki-ng's 0x300 bytes
		eventCount: uint8(f.history.len & 0xff),
		seqNum:     f.historySeq - 1, // the newest event in the packet took the number before the next one
	}
	if len(f.queue) < feedbackHistoryPacketQueue {
		f.queue = append(f.queue, p)
	} else {
		// dropping the oldest queued packet keeps the numbering: the next packet's number still moves by every
		// event since the last packet sent
		f.queue = append(f.queue[1:], p)
		f.log.Warn("takion: feedback history packet queue overflow")
	}
	if f.history.len > feedbackHistoryResendEvents {
		f.history.len = feedbackHistoryResendEvents
	}
	f.historyDirty = false
}

// wait sleeps until the state changes, stop is called or the timeout ends; f.mu is held around it
// (chiaki_cond_timedwait_pred with state_cond_check).
func (f *feedbackSender) wait(timeout time.Duration) {
	if f.stopped || f.changed {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for !f.stopped && !f.changed {
		f.mu.Unlock()
		select {
		case <-f.wake:
			f.mu.Lock()
		case <-timer.C:
			f.mu.Lock()
			return
		}
	}
}

func (f *feedbackSender) run() {
	defer close(f.done)
	f.mu.Lock()
	lastState := f.now()
	for {
		if len(f.queue) == 0 {
			now := f.now()
			timeout := feedbackStateTimeoutMax
			if elapsed := now.Sub(lastState); elapsed < feedbackStateTimeoutMax {
				timeout = feedbackStateTimeoutMax - elapsed
			}
			// wake up in time for the next tail repeat of the last history packet
			if f.tailResends < len(feedbackHistoryTail) {
				untilDue := max(f.lastSent.Add(feedbackHistoryTail[f.tailResends]).Sub(now), 0)
				timeout = min(timeout, untilDue)
			}
			f.wait(timeout)
		}
		if f.stopped {
			break
		}

		now := f.now()
		sendState := now.Sub(lastState) >= feedbackStateTimeoutMax
		stateNow := f.state
		var sendHistory bool
		var hp historyPacket

		if f.changed {
			f.changed = false
			// a change sends the state at once, unless nothing the state carries changed; that also holds back a
			// state that is due, until the next round
			sendState = !stateNow.feedbackEqual(&f.statePrev)
		}
		var stateSeq uint16
		if sendState {
			stateSeq = f.stateSeqNum
			f.stateSeqNum++
		}

		switch {
		case len(f.queue) > 0:
			hp = f.queue[0]
			f.queue = f.queue[1:]
			sendHistory = true
			f.last = hp
			f.lastSent = now
			f.tailResends = 0
		case len(f.last.payload) > 0 && f.tailResends < len(feedbackHistoryTail) &&
			!now.Before(f.lastSent.Add(feedbackHistoryTail[f.tailResends])):
			hp = f.last // nothing new since: the same packet again, with the same number
			f.tailResends++
			sendHistory = true
		}
		f.mu.Unlock()

		if sendState {
			if err := f.tr.sendFeedbackState(stateSeq, &stateNow); err != nil {
				f.log.Debug("takion: sending feedback state failed", "err", err)
			}
		}
		if sendHistory {
			if err := f.tr.sendFeedbackHistory(hp.seqNum, hp.eventCount, hp.payload); err != nil {
				f.log.Debug("takion: sending feedback history failed", "err", err)
			}
		}

		f.mu.Lock()
		if sendState {
			f.statePrev = stateNow
			lastState = f.now()
		}
	}
	f.mu.Unlock()
}
