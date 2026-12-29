package ffmpeg

/*
#cgo pkg-config: libavutil

#include <libavutil/frame.h>
*/
import "C"

import (
	"math"

	"github.com/asticode/go-astiav"
)

// framePtsFiller gives every decoded frame a usable PTS, the way the ffmpeg CLI
// does. Some sources mostly carry decode timestamps, for example VC-1 in
// Matroska's VfW compatibility mode, while encoders need a PTS on every frame.
type framePtsFiller struct {
	previousPts      int64
	previousDuration int64
	hasPrevious      bool
}

// fill sets frame's PTS to libavcodec's best-effort timestamp, which is the
// frame's own PTS unless the stream's PTS are missing or unreliable. It must
// also replace a PTS that is present: a stream can have one on B-frames only,
// and mixing those with DTS-based timestamps puts frames out of order.
//
// A frame without a usable timestamp starts at the end of the previous frame.
// frameRate and timeBase give the length of a frame that has no duration of its
// own.
func (fpf *framePtsFiller) fill(frame *astiav.Frame, frameRate, timeBase astiav.Rational) {
	// go-astiav does not expose these two AVFrame fields.
	avFrame := (*C.AVFrame)(frame.UnsafePointer())
	bestEffortPts := int64(avFrame.best_effort_timestamp)
	duration := int64(avFrame.duration)

	pts := bestEffortPts
	if pts == astiav.NoPtsValue {
		pts = frame.Pts()
	}

	// Frames drained at the end of the stream have no DTS, so libavcodec either
	// has no best-effort timestamp for them or could not correct it.
	drained := frame.PktDts() == astiav.NoPtsValue

	switch {
	case fpf.hasPrevious && (pts == astiav.NoPtsValue || drained && pts <= fpf.previousPts):
		pts = fpf.previousPts + fpf.previousDuration
	case pts == astiav.NoPtsValue:
		pts = 0
	}

	frame.SetPts(pts)

	if duration <= 0 && frameRate.Num() > 0 && timeBase.Num() > 0 {
		duration = int64(math.Round(1 / (frameRate.Float64() * timeBase.Float64())))
	}

	fpf.previousPts = pts
	fpf.previousDuration = max(duration, 1)
	fpf.hasPrevious = true
}
