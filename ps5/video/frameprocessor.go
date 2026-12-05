// Ported from chiaki-ng lib/src/frameprocessor.c (AGPL-3.0).

package video

import (
	"encoding/binary"
	"errors"

	"github.com/devXpro/homie-ps5/ps5/takion"
)

// unitSlotsMax is the most units a frame may have (UNIT_SLOTS_MAX).
const unitSlotsMax = 512

// flushResult is how a frame came out of the frame processor (ChiakiFrameProcessorFlushResult).
type flushResult int

const (
	flushSuccess    flushResult = iota // every source unit arrived
	flushFECSuccess                    // lost source units were restored from the FEC units
	flushFECFailed                     // too many units lost: the frame is unusable
	flushFailed                        // no frame to flush
)

// frameProcessor collects the units of one video frame and puts the frame together (ChiakiFrameProcessor).
//
// A frame of k source units and m FEC units comes as k+m packets of one frame index. Each source unit starts with
// a big-endian 16-bit count of the zero bytes cut off its end, so that every source unit, padded back, is as long as
// a FEC unit: unitSize. The FEC code works on the padded units; the frame is the source units without those two
// bytes, one after the other: the codec's Annex-B access unit.
type frameProcessor struct {
	buf            []byte // the k+m unit slots of unitSize bytes, zero where nothing arrived
	sizes          []int  // the data size of each slot, 0 while it is missing
	unitSize       int    // buf_size_per_unit
	sourceExpected int
	fecExpected    int
	sourceReceived int
	fecReceived    int
	flushed        bool // the frame was handed on: later units only count for the stats
}

func (fp *frameProcessor) unit(i int) []byte {
	return fp.buf[i*fp.unitSize : (i+1)*fp.unitSize]
}

// allocFrame starts a frame with its first packet (chiaki_frame_processor_alloc_frame). On an error the processor
// holds no frame: its units are refused and its flush fails.
func (fp *frameProcessor) allocFrame(p *takion.AVPacket) error {
	fp.sourceExpected, fp.fecExpected, fp.sourceReceived, fp.fecReceived = 0, 0, 0, 0
	fp.sizes = fp.sizes[:0]
	fp.flushed = false
	if p.UnitsTotal < p.UnitsFEC {
		return errors.New("video: packet with fewer units in its frame than FEC units")
	}
	source := int(p.UnitsTotal - p.UnitsFEC)
	fec := max(int(p.UnitsFEC), 1) // chiaki-ng keeps a slot for one FEC unit even when there is none

	size := len(p.Data)
	if p.Video && int(p.UnitIndex) < source {
		if len(p.Data) < 2 {
			return errors.New("video: source unit too short for its padding size")
		}
		size += int(binary.BigEndian.Uint16(p.Data))
	}
	if size == 0 {
		return errors.New("video: empty unit")
	}
	slots := source + fec
	if slots > unitSlotsMax {
		return errors.New("video: frame with too many units")
	}

	fp.unitSize = size
	fp.sourceExpected, fp.fecExpected = source, fec
	if cap(fp.sizes) < slots {
		fp.sizes = make([]int, slots)
	}
	fp.sizes = fp.sizes[:slots]
	clear(fp.sizes)
	if n := slots * size; cap(fp.buf) < n {
		fp.buf = make([]byte, n)
	} else {
		fp.buf = fp.buf[:n]
		clear(fp.buf)
	}
	return nil
}

// putUnit takes one unit of the current frame (chiaki_frame_processor_put_unit). Data is copied.
func (fp *frameProcessor) putUnit(p *takion.AVPacket) error {
	i := int(p.UnitIndex)
	switch {
	case p.UnitIndex >= p.UnitsTotal:
		return errors.New("video: unit index outside its frame")
	case i >= len(fp.sizes):
		return errors.New("video: unit index too high for the frame")
	case len(p.Data) == 0:
		return errors.New("video: empty unit")
	case len(p.Data) > fp.unitSize:
		return errors.New("video: unit bigger than the frame's unit size")
	case fp.sizes[i] != 0:
		return errors.New("video: duplicate unit")
	}
	fp.sizes[i] = len(p.Data)
	if !fp.flushed {
		copy(fp.unit(i), p.Data)
	}
	if i < fp.sourceExpected {
		fp.sourceReceived++
	} else {
		fp.fecReceived++
	}
	return nil
}

// flushPossible reports whether enough units arrived to put the frame together, with FEC if needed
// (chiaki_frame_processor_flush_possible).
func (fp *frameProcessor) flushPossible() bool {
	return fp.sourceExpected > 0 && fp.sourceReceived+fp.fecReceived >= fp.sourceExpected
}

// stats returns the units of the current frame that arrived and those that did not
// (chiaki_frame_processor_report_packet_stats).
func (fp *frameProcessor) stats() (received, lost uint64) {
	r := fp.sourceReceived + fp.fecReceived
	l := fp.sourceExpected + fp.fecExpected - r
	if r < 0 || l < 0 {
		return 0, 0 // cannot happen: units are only counted once, into their slots
	}
	return uint64(r), uint64(l)
}

// flush restores lost source units from the FEC units if needed and returns the frame (chiaki_frame_processor_flush).
// The frame is a new slice. Unlike chiaki-ng, a frame that still misses a source unit after FEC, or has a source
// unit too short for its padding size, counts as flushFECFailed: a screenshot needs the whole picture.
func (fp *frameProcessor) flush() ([]byte, flushResult) {
	if fp.sourceExpected == 0 || fp.flushed {
		return nil, flushFailed
	}
	fp.flushed = true
	result := flushSuccess
	if fp.sourceReceived < fp.sourceExpected {
		if err := fp.fec(); err != nil {
			return nil, flushFECFailed
		}
		result = flushFECSuccess
	}
	n := 0
	for i := range fp.sourceExpected {
		if fp.sizes[i] < 2 {
			return nil, flushFECFailed
		}
		n += fp.sizes[i] - 2
	}
	frame := make([]byte, 0, n)
	for i := range fp.sourceExpected {
		frame = append(frame, fp.unit(i)[2:fp.sizes[i]]...)
	}
	return frame, result
}

// fec restores the lost source units and their sizes (chiaki_frame_processor_fec).
func (fp *frameProcessor) fec() error {
	slots := fp.sourceExpected + fp.fecExpected
	units := make([][]byte, slots)
	lost := make([]bool, slots)
	for i := range slots {
		units[i] = fp.unit(i)
		lost[i] = fp.sizes[i] == 0
	}
	if err := fecDecode(units, fp.sourceExpected, fp.fecExpected, lost); err != nil {
		return err
	}
	for i := range fp.sourceExpected {
		padding := int(binary.BigEndian.Uint16(units[i]))
		if padding >= fp.unitSize {
			return errors.New("video: restored unit with a padding size beyond the unit")
		}
		fp.sizes[i] = fp.unitSize - padding
	}
	return nil
}
