// Ported from chiaki-ng lib/src/videoreceiver.c and lib/include/chiaki/seqnum.h (AGPL-3.0).

package video

import (
	"log/slog"

	"github.com/devXpro/homie-ps5/ps5/takion"
)

// receiver puts video frames together from the stream's packets as chiaki-ng's video receiver does: frames by index,
// one frame at a time, flushed as soon as enough units arrived, lost frames reported to the console. It is not safe
// for concurrent use.
//
// What differs from chiaki_video_receiver_av_packet, because a screenshot starts in the middle of a stream and only
// needs one keyframe:
//   - the first frame seen is the start: the frames before it are not reported as corrupt;
//   - a frame is flushed when enough units are there or when a newer frame starts, not when its last unit comes
//     (the last unit can come early when the source does not keep the units in order);
//   - every frame that comes out whole is complete. chiaki-ng does not count the P-frames it skips while it waits
//     for an IDR frame as complete, so every later frame reports them to the console as corrupt again; a
//     screenshot decodes no P-frame, and those reports would tell of losses that did not happen;
//   - the codec header is not handed on when the adaptive stream changes: the caller takes it from StreamInfo;
//   - no slice header rewriting for missing reference frames (chiaki_bitstream_slice_set_reference_frame).
type receiver struct {
	log      *slog.Logger
	profiles int // the resolutions of StreamInfo

	profileCur   int    // -1 until the first packet
	started      bool   // frameCur holds a frame
	frameCur     uint16 // the frame being put together
	curDone      bool   // frameCur was flushed: chiaki-ng's frame_index_prev == frame_index_cur
	prevComplete uint16 // the last frame that came out whole
	fp           frameProcessor

	// frameStats gets the units of each frame that arrived and those that did not, for the congestion reports.
	frameStats func(received, lost uint64)
	// corrupt gets the frames that were lost (start to end, inclusive), for the console.
	corrupt func(start, end uint16)
	// failed is called when a frame could not be restored: chiaki-ng asks for an IDR frame then.
	failed func()
	// frame gets each complete frame (an Annex-B access unit) and the adaptive stream it belongs to.
	frame func(index uint16, profile int, data []byte, result flushResult)
}

func newReceiver(log *slog.Logger, profiles int) *receiver {
	return &receiver{log: log, profiles: profiles, profileCur: -1}
}

// push takes one AV packet; audio is ignored (chiaki_video_receiver_av_packet).
func (r *receiver) push(p *takion.AVPacket) {
	if !p.Video {
		return
	}
	index := p.FrameIndex
	if r.started && seqNum16Lt(index, r.frameCur) {
		r.log.Debug("video: packet of an old frame", "frame", index, "current", r.frameCur)
		return
	}

	if r.profileCur < 0 || r.profileCur != int(p.AdaptiveStreamIndex) {
		if int(p.AdaptiveStreamIndex) >= r.profiles {
			r.log.Debug("video: packet with an adaptive stream index beyond STREAMINFO",
				"index", p.AdaptiveStreamIndex, "profiles", r.profiles)
			return
		}
		r.profileCur = int(p.AdaptiveStreamIndex)
		r.log.Debug("video: adaptive stream", "index", r.profileCur)
	}

	if !r.started || seqNum16Gt(index, r.frameCur) {
		if r.started {
			if r.frameStats != nil {
				r.frameStats(r.fp.stats())
			}
			if !r.curDone {
				r.flushFrame() // the last frame is not complete, try what came
			}
		} else {
			r.prevComplete = index - 1
		}
		if next := r.prevComplete + 1; seqNum16Gt(index, next) {
			r.log.Debug("video: missing or corrupt frames", "from", next, "to", index-1)
			r.corrupt(next, index-1)
		}
		r.started, r.frameCur, r.curDone = true, index, false
		if err := r.fp.allocFrame(p); err != nil {
			r.log.Debug("video: cannot start frame", "frame", index, "err", err)
		}
	}

	if err := r.fp.putUnit(p); err != nil {
		r.log.Debug("video: cannot take unit", "frame", index, "unit", p.UnitIndex, "err", err)
	}
	if !r.curDone && r.fp.flushPossible() {
		r.flushFrame()
	}
}

// flushFrame puts the current frame together and hands it on (chiaki_video_receiver_flush_frame).
func (r *receiver) flushFrame() {
	index := r.frameCur
	data, result := r.fp.flush()
	switch result {
	case flushFailed:
		r.log.Debug("video: no frame to flush", "frame", index)
		return
	case flushFECFailed:
		next := r.prevComplete + 1
		r.log.Debug("video: frame lost, FEC could not restore it", "frame", index)
		r.corrupt(next, index)
		r.failed()
		r.curDone = true
		return
	}
	r.curDone = true
	r.prevComplete = index
	r.frame(index, r.profileCur, data, result)
}

// seqNum16Lt and seqNum16Gt compare 16-bit serial numbers after RFC 1982, as chiaki-ng does.
func seqNum16Lt(a, b uint16) bool {
	if a == b {
		return false
	}
	d := int32(b) - int32(a)
	return (a < b && d < 1<<15) || (a > b && -d > 1<<15)
}

func seqNum16Gt(a, b uint16) bool {
	if a == b {
		return false
	}
	d := int32(b) - int32(a)
	return (a < b && d > 1<<15) || (a > b && -d < 1<<15)
}
