// Ported from chiaki-ng lib/src/reorderqueue.c (AGPL-3.0).

package takion

// dropStrategy says which element a full reorder queue gives up for a new one.
type dropStrategy int

const (
	dropEnd   dropStrategy = iota // drop the new element (the one with the highest number)
	dropBegin                     // drop the elements with the lowest numbers
)

type reorderEntry[T any] struct {
	value T
	set   bool
}

// reorderQueue puts elements numbered by wrapping sequence numbers back in order. It is chiaki's
// ChiakiReorderQueue: a ring of 2^sizeExp slots starting at begin, count slots in use.
type reorderQueue[T any] struct {
	sizeExp  uint
	entries  []reorderEntry[T]
	begin    uint64
	count    uint64
	gt, lt   func(a, b uint64) bool
	add      func(a, b uint64) uint64
	strategy dropStrategy
	onDrop   func(seqNum uint64, value T)
}

func newReorderQueue16[T any](sizeExp uint, start uint16) *reorderQueue[T] {
	return &reorderQueue[T]{
		sizeExp: sizeExp,
		entries: make([]reorderEntry[T], 1<<sizeExp),
		begin:   uint64(start),
		gt:      func(a, b uint64) bool { return seqNum16Gt(uint16(a&0xffff), uint16(b&0xffff)) },
		lt:      func(a, b uint64) bool { return seqNum16Lt(uint16(a&0xffff), uint16(b&0xffff)) },
		add:     func(a, b uint64) uint64 { return (a + b) & 0xffff },
	}
}

func newReorderQueue32[T any](sizeExp uint, start uint32) *reorderQueue[T] {
	return &reorderQueue[T]{
		sizeExp: sizeExp,
		entries: make([]reorderEntry[T], 1<<sizeExp),
		begin:   uint64(start),
		gt:      func(a, b uint64) bool { return seqNum32Gt(uint32(a&0xffffffff), uint32(b&0xffffffff)) },
		lt:      func(a, b uint64) bool { return seqNum32Lt(uint32(a&0xffffffff), uint32(b&0xffffffff)) },
		add:     func(a, b uint64) uint64 { return (a + b) & 0xffffffff },
	}
}

func (q *reorderQueue[T]) size() uint64 { return 1 << q.sizeExp }

func (q *reorderQueue[T]) idx(seqNum uint64) uint64 { return seqNum & (q.size() - 1) }

func (q *reorderQueue[T]) ge(a, b uint64) bool { return a == b || q.gt(a, b) }

func (q *reorderQueue[T]) drop(seqNum uint64, value T) {
	if q.onDrop != nil {
		q.onDrop(seqNum, value)
	}
}

// close hands every element still queued to the drop callback (chiaki_reorder_queue_fini).
func (q *reorderQueue[T]) close() {
	for i := uint64(0); i < q.count; i++ {
		seqNum := q.add(q.begin, i)
		e := &q.entries[q.idx(seqNum)]
		if e.set {
			q.drop(seqNum, e.value)
			e.set = false
		}
	}
}

// push puts value at seqNum. Depending on the drop strategy it may drop elements; the new element itself is
// dropped when the slot is taken already or seqNum is before the next element to pull.
func (q *reorderQueue[T]) push(seqNum uint64, value T) {
	end := q.add(q.begin, q.count)

	if q.ge(seqNum, q.begin) && q.lt(seqNum, end) {
		e := &q.entries[q.idx(seqNum)]
		if e.set { // received twice
			q.drop(seqNum, value)
			return
		}
		e.value = value
		e.set = true
		return
	}

	if q.lt(seqNum, q.begin) {
		q.drop(seqNum, value)
		return
	}

	if !q.ge(seqNum, end) {
		// Comparisons are undefined at half the number space. An empty queue that drops from the begin
		// rebases to the new element, anything else drops it.
		if q.count == 0 && q.strategy == dropBegin {
			q.begin = seqNum
			end = seqNum
		} else {
			q.drop(seqNum, value)
			return
		}
	}

	freeElems := q.size() - q.count
	totalEnd := q.add(end, freeElems)
	newEnd := q.add(seqNum, 1)
	if q.lt(totalEnd, newEnd) {
		if q.strategy == dropEnd {
			q.drop(seqNum, value)
			return
		}
		// drop from the begin until empty or there is room
		for q.count > 0 && q.lt(totalEnd, newEnd) {
			e := &q.entries[q.idx(q.begin)]
			if e.set {
				q.drop(q.begin, e.value)
				e.set = false
			}
			q.begin = q.add(q.begin, 1)
			q.count--
			freeElems = q.size() - q.count
			totalEnd = q.add(end, freeElems)
		}
		if q.count == 0 {
			q.begin = seqNum
		}
	}

	// move the end up to newEnd
	end = q.add(q.begin, q.count)
	for q.lt(end, newEnd) {
		q.count++
		q.entries[q.idx(end)].set = false
		end = q.add(q.begin, q.count)
	}

	e := &q.entries[q.idx(seqNum)]
	e.set = true
	e.value = value
}

// pull takes the next element in order. ok is false when the queue is empty or the next element is missing.
func (q *reorderQueue[T]) pull() (seqNum uint64, value T, ok bool) {
	if q.count == 0 {
		return 0, value, false
	}
	e := &q.entries[q.idx(q.begin)]
	if !e.set {
		return 0, value, false
	}
	seqNum, value = q.begin, e.value
	var zero T
	e.value, e.set = zero, false
	q.begin = q.add(q.begin, 1)
	q.count--
	return seqNum, value, true
}

// peek returns the element at index (an offset from begin, not a sequence number) without removing it.
func (q *reorderQueue[T]) peek(index uint64) (seqNum uint64, value T, ok bool) {
	if index >= q.count {
		return 0, value, false
	}
	seqNum = q.add(q.begin, index)
	e := &q.entries[q.idx(seqNum)]
	if !e.set {
		return 0, value, false
	}
	return seqNum, e.value, true
}

// dropAt drops the element at index (an offset from begin). begin does not move.
func (q *reorderQueue[T]) dropAt(index uint64) {
	if index >= q.count {
		return
	}
	seqNum := q.add(q.begin, index)
	e := &q.entries[q.idx(seqNum)]
	if !e.set {
		return
	}
	q.drop(seqNum, e.value)
	var zero T
	e.value, e.set = zero, false

	// shrink count down to the last set element
	if index == q.count-1 {
		for !e.set {
			q.count--
			if q.count == 0 {
				break
			}
			seqNum = q.add(q.begin, q.count-1)
			e = &q.entries[q.idx(seqNum)]
		}
	}
}

// skip moves begin forward by n slots that hold no element (the AV reorder timeout in takion.c).
func (q *reorderQueue[T]) skip(n uint64) {
	q.begin = q.add(q.begin, n)
	q.count -= n
}
