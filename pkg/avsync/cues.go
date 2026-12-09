package avsync

import (
	"math"
	"sort"
)

const (
	// maxCueSeconds caps the length of a single cue. Cues with no explicit end
	// (PGS display sets never cleared, text packets without a duration) would
	// otherwise stretch to the next cue and swamp the score with silence.
	maxCueSeconds = 10.0
	// pgsSegmentPCS is the PGS Presentation Composition Segment type.
	pgsSegmentPCS = 0x16
	// pgsPCSObjectCountOffset is the offset of number_of_composition_objects
	// inside a PCS payload: width(2) height(2) frame_rate(1)
	// composition_number(2) composition_state(1) palette_update_flag(1)
	// palette_id(1).
	pgsPCSObjectCountOffset = 10
)

// Interval is a half-open time range in seconds.
type Interval struct {
	Start float64
	End   float64
}

// CueKind selects how subtitle packets are turned into cue intervals.
type CueKind int

const (
	// CueKindTimed is for codecs whose packets carry their own display
	// duration (text subtitles, most VobSub/DVB muxes). A packet without a
	// duration lasts until the next packet.
	CueKindTimed CueKind = iota
	// CueKindPGS is for HDMV PGS, where a display set with composition
	// objects shows a subtitle and a display set without any clears it.
	CueKindPGS
)

// cueBuilder collects cue intervals from subtitle packets in demux order.
type cueBuilder struct {
	kind  CueKind
	cues  []Interval
	open  bool
	start float64
}

// addPacket records one subtitle packet starting at pts with the given
// duration (seconds; zero or negative when unknown) and payload.
func (cb *cueBuilder) addPacket(pts, duration float64, payload []byte) {
	if math.IsNaN(pts) {
		return
	}

	switch cb.kind {
	case CueKindPGS:
		objects, ok := pgsCompositionObjects(payload)
		if !ok {
			return
		}

		cb.closeOpen(pts)

		if objects > 0 {
			cb.open = true
			cb.start = pts
		}
	default:
		cb.closeOpen(pts)

		if len(payload) == 0 {
			return
		}

		if duration > 0 {
			cb.cues = append(cb.cues, Interval{Start: pts, End: pts + min(duration, maxCueSeconds)})
			return
		}

		cb.open = true
		cb.start = pts
	}
}

// closeOpen ends any open cue at end.
func (cb *cueBuilder) closeOpen(end float64) {
	if !cb.open {
		return
	}

	cb.open = false

	if end > cb.start {
		cb.cues = append(cb.cues, Interval{Start: cb.start, End: min(end, cb.start+maxCueSeconds)})
	}
}

// finish returns the cues sorted by start time. A cue still open at the end
// of the stream is given a nominal length.
func (cb *cueBuilder) finish() []Interval {
	if cb.open {
		cb.cues = append(cb.cues, Interval{Start: cb.start, End: cb.start + maxCueSeconds/2})
		cb.open = false
	}

	sort.Slice(cb.cues, func(i, j int) bool { return cb.cues[i].Start < cb.cues[j].Start })

	return cb.cues
}

// pgsCompositionObjects parses the segments in a PGS packet and returns the
// number_of_composition_objects of its Presentation Composition Segment.
// ok is false when the packet holds no PCS (e.g. a packet carrying only
// palette or object data).
func pgsCompositionObjects(payload []byte) (objects int, ok bool) {
	for pos := 0; pos+3 <= len(payload); {
		segmentType := payload[pos]
		size := int(payload[pos+1])<<8 | int(payload[pos+2])
		body := pos + 3

		if body+size > len(payload) {
			return 0, false
		}

		if segmentType == pgsSegmentPCS && size > pgsPCSObjectCountOffset {
			return int(payload[body+pgsPCSObjectCountOffset]), true
		}

		pos = body + size
	}

	return 0, false
}

// CueSeconds returns the total time covered by cues, counting overlapping
// cues once. cues must be sorted by start time, as Scan returns them.
func CueSeconds(cues []Interval) float64 {
	var total, coveredUntil float64

	for _, cue := range cues {
		start := max(cue.Start, coveredUntil)
		if cue.End > start {
			total += cue.End - start
		}

		coveredUntil = max(coveredUntil, cue.End)
	}

	return total
}
