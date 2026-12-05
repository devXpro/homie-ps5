// Ported from chiaki-ng test/reorderqueue.c (AGPL-3.0).

package takion

import "testing"

// dropRecord counts the drops per element value, as the drop callback of chiaki's test does.
type dropRecord struct {
	count  [16]uint64
	seqNum [16]uint64
}

func (r *dropRecord) drop(seqNum uint64, v int) {
	r.count[v]++
	r.seqNum[v] = seqNum
}

// only checks that the drops are exactly the given values (each once).
func (r *dropRecord) only(t *testing.T, values ...int) {
	t.Helper()
	want := map[int]bool{}
	for _, v := range values {
		want[v] = true
	}
	for i, c := range r.count {
		if (want[i] && c != 1) || (!want[i] && c != 0) {
			t.Fatalf("drops: %v, want exactly %v", r.count, values)
		}
	}
}

func (r *dropRecord) reset() { *r = dropRecord{} }

func pullWant(t *testing.T, q *reorderQueue[int], seqNum uint64, v int) {
	t.Helper()
	s, got, ok := q.pull()
	if !ok || s != seqNum || got != v {
		t.Fatalf("pull = (%d, %d, %v), want (%d, %d, true)", s, got, ok, seqNum, v)
	}
}

func TestReorderQueue16(t *testing.T) {
	q := newReorderQueue16[int](2, 42)
	if q.size() != 4 || q.count != 0 {
		t.Fatalf("size %d count %d", q.size(), q.count)
	}
	q.strategy = dropEnd
	var rec dropRecord
	q.onDrop = rec.drop

	// pull from empty
	if _, _, ok := q.pull(); ok || q.count != 0 {
		t.Fatal("pulled from an empty queue")
	}

	// push one, pull one
	q.push(42, 0)
	if q.count != 1 {
		t.Fatal("count after push")
	}
	pullWant(t, q, 42, 0)
	if q.count != 0 || rec.count[0] != 0 {
		t.Fatal("after pull")
	}

	// push outdated
	q.push(42, 0)
	if q.count != 0 || rec.count[0] != 1 || rec.seqNum[0] != 42 {
		t.Fatalf("outdated push: count %d, drops %v", q.count, rec.count)
	}
	rec.reset()

	// push until full out of order and try to pull in between
	for i, s := range []uint64{46, 45, 44} {
		q.push(s, i+1)
		if _, _, ok := q.pull(); ok {
			t.Fatalf("pulled after pushing %d", s)
		}
	}
	q.push(43, 4)
	rec.only(t)

	// full, and dropEnd drops the new element
	q.push(47, 5)
	rec.only(t, 5)
	if rec.seqNum[5] != 47 {
		t.Fatal("dropped seq num")
	}
	rec.reset()

	// dropBegin drops the oldest instead
	q.strategy = dropBegin
	q.push(47, 5)
	rec.only(t, 4)
	if rec.seqNum[4] != 43 {
		t.Fatal("dropped seq num")
	}
	rec.reset()

	// pull all, in order
	pullWant(t, q, 44, 3)
	pullWant(t, q, 45, 2)
	pullWant(t, q, 46, 1)
	pullWant(t, q, 47, 5)
	if _, _, ok := q.pull(); ok || q.count != 0 {
		t.Fatal("queue not empty")
	}
	rec.only(t)

	// something much higher relocates the queue
	q.push(1337, 6)
	if q.count != 1 {
		t.Fatal("count after relocation")
	}
	rec.only(t)
	pullWant(t, q, 1337, 6)
	if q.count != 0 {
		t.Fatal("count after pull")
	}

	// the same with an element in the queue that is dropped
	q.push(1338, 7)
	if q.count != 1 {
		t.Fatal("count")
	}
	rec.only(t)
	q.push(2000, 8)
	if q.count != 1 {
		t.Fatal("count after relocation")
	}
	rec.only(t, 7)
	if rec.seqNum[7] != 1338 {
		t.Fatal("dropped seq num")
	}
	pullWant(t, q, 2000, 8)
	if q.count != 0 {
		t.Fatal("count after pull")
	}
}

func TestReorderQueueDrop(t *testing.T) {
	q := newReorderQueue16[int](2, 42)
	var rec dropRecord
	q.onDrop = rec.drop

	q.push(42, 0)
	q.push(43, 1)
	q.push(44, 2)
	if q.count != 3 {
		t.Fatal("count")
	}

	// drop the head: it is neither peeked nor pulled afterwards
	q.dropAt(0)
	if rec.count[0] != 1 || rec.seqNum[0] != 42 {
		t.Fatal("head not dropped")
	}
	if _, _, ok := q.peek(0); ok {
		t.Fatal("peeked a dropped element")
	}
	if _, _, ok := q.pull(); ok {
		t.Fatal("pulled a dropped element")
	}

	// dropping it again does nothing
	q.dropAt(0)
	if rec.count[0] != 1 {
		t.Fatal("dropped twice")
	}

	// drop the tail: count shrinks to the last set element
	q.dropAt(2)
	if rec.count[2] != 1 || q.count != 2 {
		t.Fatalf("tail drop: drops %v count %d", rec.count, q.count)
	}

	// a packet pushed into the dropped head slot comes out, then the remaining one
	q.push(42, 3)
	if rec.count[3] != 0 {
		t.Fatal("refilled head dropped")
	}
	pullWant(t, q, 42, 3)
	pullWant(t, q, 43, 1)
	if q.count != 0 {
		t.Fatal("queue not empty")
	}
}

func TestReorderQueueSkip(t *testing.T) {
	q := newReorderQueue16[int](4, 0xfffe)
	q.push(1, 1) // wraps: 0xfffe, 0xffff and 0 are missing before it
	if _, _, ok := q.pull(); ok {
		t.Fatal("pulled across a gap")
	}
	if q.count != 4 {
		t.Fatalf("count %d, want 4", q.count)
	}
	q.skip(2)
	if _, _, ok := q.pull(); ok {
		t.Fatal("pulled a missing element")
	}
	q.skip(1)
	pullWant(t, q, 1, 1)
}
