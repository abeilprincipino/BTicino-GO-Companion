package app

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"bticino-go-companion/internal/config"
	"bticino-go-companion/internal/core"
	"bticino-go-companion/internal/media"

	"github.com/pion/rtp"
)

// ringHolderStartupTimeout bounds the stream startup the holder waits for: the
// same budget a card's offer gets.
const ringHolderStartupTimeout = 15 * time.Second

// ringHolderCoordinator is the part of the stream coordinator the ring holder
// uses.
type ringHolderCoordinator interface {
	AcquireRingingPreview(lifecycleCtx, startupCtx context.Context, entrypoint config.Entrypoint, events media.SourceEvents) (*media.StreamLease, error)
	Leave(*media.StreamLease) bool
	RetargetStream(from string, to config.Entrypoint) bool
}

// ringClip is the recording the holder feeds while it holds the stream:
// *media.RingClip. See docs/superpowers/specs/2026-10-26-ring-clip-design.md.
type ringClip interface {
	VideoRTP(*rtp.Packet)
	// Retarget makes the clip another entrypoint's.
	Retarget(entrypointID string)
	// Pause and Resume carry the clip through a street panel's repeated
	// call: see media.RingClip.Resume.
	Pause()
	Resume() bool
	Close()
}

// ringHolder opens the intercom stream on every SIP ring. The companion
// receives video only when it asks for it, so without this no doorbell picture
// is taken while no card is open. It keeps the stream until the answer or the
// end of the ring, so a card opening later joins it rather than asking the
// intercom for video on a new port mid-ring, and it records the first seconds
// of the ring as a clip. See
// docs/superpowers/specs/2026-10-22-shared-ringing-stream-design.md.
type ringHolder struct {
	coordinator ringHolderCoordinator
	startClip   func(entrypointID string) ringClip
	entrypoints func() []config.Entrypoint
	logger      *slog.Logger
	// repeatWindow is how long a parked clip waits for the repeated call.
	repeatWindow time.Duration

	mu sync.Mutex
	// generation changes on every ring and every end of one, so an acquire
	// that completes late knows its ring is gone.
	generation uint64
	lease      *media.StreamLease
	// clip records the ring while the holder has the stream. It is closed with
	// the lease, so the answer ends the recording.
	clip ringClip
	// opened is the entrypoint the ring's stream was opened for, ring the one
	// the ring belongs to, and streamAt and clipAt the ones the stream and the
	// clip are labelled with. ring moves when a C100X names the external unit
	// that rang after the ring frame; see retarget. They keep their values
	// after the ring, since a picture may still be on its way, until the next
	// ring.
	opened, ring, streamAt, clipAt core.EntrypointID
	// parked is the clip of a ring the street panel ended itself, paused
	// while it may call again for the same visitor (see repeatRingGuard);
	// parkedAt says which entrypoint, and parkTimer closes the clip when the
	// panel does not call again. resume is set by the guard when the next
	// call is that repeated call, so the clip goes on with it.
	parked    ringClip
	parkedAt  core.EntrypointID
	parkTimer *time.Timer
	resume    bool
	// clipStreamOver, set when the holder leaves the stream of clip, keeps
	// that stream's end from closing a clip that goes on.
	clipStreamOver *atomic.Bool
	// moveMu runs the relabelling of the stream one move at a time.
	moveMu sync.Mutex
}

func newRingHolder(coordinator ringHolderCoordinator, startClip func(entrypointID string) ringClip, entrypoints func() []config.Entrypoint, logger *slog.Logger) *ringHolder {
	return &ringHolder{
		coordinator: coordinator, startClip: startClip, entrypoints: entrypoints,
		logger: logger.With("component", "ring_holder"), repeatWindow: repeatRingWindow,
	}
}

// route follows the call events and passes every event on to next. The answer
// is seen after PromoteRinging when routeRingingPreview wraps this, so a card
// on the stream is promoted before the holder steps away.
func (h *ringHolder) route(next func(core.Event)) func(core.Event) {
	return func(event core.Event) {
		switch event := event.(type) {
		case core.IncomingCallStarted:
			h.hold(event.EntrypointID)
		case core.RingRetargeted:
			h.retarget(event.From, event.To)
		case core.IncomingCallEnded:
			h.end()
		case core.CallAnswered, core.CallDeclined, core.CallHungUp:
			h.release()
		}

		next(event)
	}
}

func (h *ringHolder) hold(entrypointID core.EntrypointID) {
	h.mu.Lock()
	h.generation++
	generation := h.generation
	previous, previousClip := h.lease, h.clip
	h.lease, h.clip = nil, nil
	parked, parkedAt, resume := h.unpark()
	h.opened, h.ring, h.streamAt, h.clipAt = entrypointID, entrypointID, entrypointID, entrypointID
	h.mu.Unlock()

	if previousClip != nil {
		previousClip.Close()
	}

	if previous != nil {
		h.coordinator.Leave(previous)
	}

	// The repeated call of a street panel is the same visitor: its video goes
	// on in the first call's clip.
	var clip ringClip

	if parked != nil {
		if resume && parkedAt == entrypointID && parked.Resume() {
			clip = parked
			h.logger.Info("ring clip goes on with the repeated call", "entrypoint_id", entrypointID)
		} else {
			parked.Close()
		}
	}

	entrypoint, ok := h.entrypoint(entrypointID)
	if !ok {
		if clip != nil {
			clip.Close()
		}

		h.logger.Debug("ring holder skipped; the entrypoint cannot stream", "entrypoint_id", entrypointID)

		return
	}

	go h.acquire(generation, entrypoint, clip)
}

// acquire opens the ring's stream and records it in clip, or in a new clip
// when clip is nil.
func (h *ringHolder) acquire(generation uint64, entrypoint config.Entrypoint, clip ringClip) {
	startupCtx, cancel := context.WithTimeout(context.Background(), ringHolderStartupTimeout)
	defer cancel()

	if clip == nil {
		clip = h.startClip(entrypoint.ID)
	}

	// A clip carried into a repeated call outlives the first call's stream:
	// only the end of the stream it records from now on ends it.
	var streamOver atomic.Bool

	streamEnded := func() {
		if !streamOver.Load() {
			clip.Close()
		}
	}
	events := media.SourceEvents{
		VideoRTP:  clip.VideoRTP,
		RemoteBYE: streamEnded,
		Failed:    func(error) { streamEnded() },
	}

	lease, err := h.coordinator.AcquireRingingPreview(context.Background(), startupCtx, entrypoint, events)
	if err != nil {
		clip.Close()
		h.logger.Warn("ring holder could not open the stream; no doorbell picture or clip for this ring", "entrypoint_id", entrypoint.ID, "error", err)

		return
	}

	h.mu.Lock()
	current := h.generation == generation
	if current {
		h.lease, h.clip, h.clipStreamOver = lease, clip, &streamOver
	}
	h.mu.Unlock()

	// The ring was answered or ended while the stream started.
	if !current {
		clip.Close()
		h.coordinator.Leave(lease)

		return
	}

	// The ring may have moved while the stream started.
	h.move()
}

// retarget follows the ring from entrypoint from to entrypoint to: a C100X
// sends the ring frame with one external unit's address and names the unit
// that rang in a later frame. The stream stays as it is, since the intercom
// sends the camera that rang, but the clip, the doorbell picture and the
// stream are labelled with to from now on.
func (h *ringHolder) retarget(from, to core.EntrypointID) {
	h.mu.Lock()
	if h.ring == "" || h.ring != from || to == "" {
		h.mu.Unlock()

		return
	}

	h.ring = to
	streaming := h.lease != nil
	h.mu.Unlock()

	h.logger.Info("ring moved to the entrypoint that rang", "from_entrypoint_id", from, "entrypoint_id", to, "stream_open", streaming)

	h.move()
}

// move labels the ring's stream and its clip with the entrypoint the ring
// belongs to now. The stream is relabelled as soon as the coordinator has it,
// even while it is still starting: until then a card of the entrypoint that
// rang finds the stream labelled with another entrypoint and is refused as
// busy, which on a C100X is the whole startup of the stream, two seconds and
// more. The clip, which acquire keeps only once the stream is up, is
// relabelled when the holder has it; acquire calls move again for that, and
// for a stream the coordinator had not reserved yet.
func (h *ringHolder) move() {
	h.moveMu.Lock()
	defer h.moveMu.Unlock()

	h.mu.Lock()
	generation := h.generation
	lease, clip, target, streamAt, clipAt := h.lease, h.clip, h.ring, h.streamAt, h.clipAt
	h.mu.Unlock()

	if target != streamAt {
		entrypoint, ok := h.entrypoint(target)
		moved := ok && h.coordinator.RetargetStream(string(streamAt), entrypoint)

		switch {
		case moved:
			streamAt = target
		case lease != nil:
			// The holder has the stream and it is not labelled with
			// streamAt: it is no longer the ring's, and nothing is left to
			// move.
			h.logger.Debug("ring stream not moved; it is no longer the ring's", "from_entrypoint_id", streamAt, "entrypoint_id", target)

			streamAt = target
		}
	}

	if clip != nil && target != clipAt {
		clip.Retarget(string(target))

		clipAt = target
	}

	h.mu.Lock()
	// A new ring resets both labels, and an ended one needs them no more.
	if h.generation == generation {
		h.streamAt, h.clipAt = streamAt, clipAt
	}
	h.mu.Unlock()
}

// ringLabel names the entrypoint a doorbell picture of a stream opened for
// entrypointID belongs to: the one the ring moved to, if it moved.
func (h *ringHolder) ringLabel(entrypointID string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.ring != "" && string(h.opened) == entrypointID {
		return string(h.ring)
	}

	return entrypointID
}

func (h *ringHolder) release() {
	h.mu.Lock()
	h.generation++
	lease, clip := h.lease, h.clip
	h.lease, h.clip, h.clipStreamOver = nil, nil, nil
	h.mu.Unlock()

	if clip != nil {
		clip.Close()
	}

	if lease != nil {
		h.coordinator.Leave(lease)
	}
}

// end follows the end of a ring call before its answer. When the entrypoint
// has ignore_repeat_ring, its street panel may have ended the call itself and
// be about to call again for the same visitor, so the clip is paused rather
// than closed for h.repeatWindow: see repeatCall.
func (h *ringHolder) end() {
	h.mu.Lock()
	clip, ring := h.clip, h.ring
	if clip == nil || !h.ignoresRepeat(ring) {
		h.mu.Unlock()
		h.release()

		return
	}

	h.generation++
	lease, streamOver := h.lease, h.clipStreamOver
	h.lease, h.clip, h.clipStreamOver = nil, nil, nil
	previous, _, _ := h.unpark()
	h.parked, h.parkedAt = clip, ring
	h.parkTimer = time.AfterFunc(h.repeatWindow, func() { h.closeParked(clip) })
	h.mu.Unlock()

	if previous != nil {
		previous.Close()
	}

	streamOver.Store(true)
	clip.Pause()

	if lease != nil {
		h.coordinator.Leave(lease)
	}
}

// repeatCall is told by the repeat ring guard, just before the call reaches
// the holder, that the incoming call is a street panel's repeated call, and
// whether it goes on as the first one (merged) or is declined.
func (h *ringHolder) repeatCall(merged bool) {
	h.mu.Lock()
	h.resume = merged && h.parked != nil
	h.mu.Unlock()
}

// unpark takes the parked clip, if any, off the holder. h.mu must be held.
func (h *ringHolder) unpark() (ringClip, core.EntrypointID, bool) {
	clip, at, resume := h.parked, h.parkedAt, h.resume
	if h.parkTimer != nil {
		h.parkTimer.Stop()
	}

	h.parked, h.parkedAt, h.parkTimer, h.resume = nil, "", nil, false

	return clip, at, resume
}

// closeParked ends a parked clip whose street panel did not call again.
func (h *ringHolder) closeParked(clip ringClip) {
	h.mu.Lock()
	if h.parked != clip {
		h.mu.Unlock()
		return
	}

	h.unpark()
	h.mu.Unlock()

	clip.Close()
}

// ignoresRepeat reports whether the entrypoint has ignore_repeat_ring.
func (h *ringHolder) ignoresRepeat(id core.EntrypointID) bool {
	for _, entrypoint := range h.entrypoints() {
		if core.EntrypointID(entrypoint.ID) == id {
			return entrypoint.IgnoreRepeatRing
		}
	}

	return false
}

func (h *ringHolder) entrypoint(id core.EntrypointID) (config.Entrypoint, bool) {
	for _, entrypoint := range h.entrypoints() {
		if core.EntrypointID(entrypoint.ID) == id && entrypoint.Capabilities.Stream {
			return entrypoint, true
		}
	}

	return config.Entrypoint{}, false
}
