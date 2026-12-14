package media

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
	"github.com/pion/rtp"
)

var ErrRingClipNotFound = errors.New("media: ring clip is not available yet")

const (
	ringClipMaxDuration      = 15 * time.Second
	ringClipMinDuration      = time.Second
	ringClipMaxBytes         = 8 << 20
	ringClipPacketBufferSize = 256
	ringClipTimescale        = 90000
	ringClipMaxTicks         = int64(ringClipMaxDuration/time.Second) * ringClipTimescale
	// ringClipMergedMaxDuration bounds a clip that goes on through a repeated
	// call (see RingClip.Resume): the first call alone takes about 7 s of it.
	ringClipMergedMaxDuration = 30 * time.Second
	ringClipMergedMaxTicks    = int64(ringClipMergedMaxDuration/time.Second) * ringClipTimescale
	// ringClipDefaultSampleDuration is 1/30 s, the length given to the only
	// sample of a one-sample clip.
	ringClipDefaultSampleDuration = 3000
	ringClipTemporaryPattern      = ".ringclip-*.mp4"
	// ringClipFreeSpaceReserve is the flash a clip must leave free: the clip is
	// not written when the directory has less than the clip plus this.
	ringClipFreeSpaceReserve = 4 << 20
)

// RingClipRecorder records the first seconds of video of every doorbell ring
// and keeps the last clip of each entrypoint. The ring holder feeds it, so a
// ring is recorded whether or not a card is open. See
// docs/superpowers/specs/2026-10-26-ring-clip-design.md.
type RingClipRecorder struct {
	mu      sync.Mutex
	dir     string
	logger  *slog.Logger
	active  *RingClip
	onSaved func()
	// freeSpace reports the free bytes of the filesystem holding dir.
	freeSpace func(dir string) (uint64, error)
}

// RingClip is the recording of one ring. Its methods are safe on a nil clip.
type RingClip struct {
	recorder *RingClipRecorder
	// mu guards entrypointID and path, which Retarget may change while the
	// clip records.
	mu           sync.Mutex
	entrypointID string
	path         string
	packets      chan clipPacket
	// segment counts the streams the clip has taken video from, less one;
	// paused drops the video between two of them. See Pause and Resume.
	segment   atomic.Uint32
	paused    atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
	// done is closed once the clip is written or discarded.
	done chan struct{}
}

// clipPacket is a video packet and the segment of the clip it belongs to.
type clipPacket struct {
	segment uint32
	packet  *rtp.Packet
}

// NewRingClipRecorder keeps the clips below dir and removes the temporary files
// a crash left behind.
func NewRingClipRecorder(dir string, logger *slog.Logger) *RingClipRecorder {
	if logger == nil {
		logger = slog.Default()
	}

	recorder := &RingClipRecorder{dir: dir, logger: logger.With("component", "ring_clip"), freeSpace: statfsFreeSpace}
	recorder.removeLeftovers()

	return recorder
}

// SetOnSaved registers a notification emitted after a clip is published.
func (r *RingClipRecorder) SetOnSaved(callback func()) {
	if r == nil {
		return
	}

	r.mu.Lock()
	r.onSaved = callback
	r.mu.Unlock()
}

// Start begins the clip of a new ring and closes the one still open: the
// intercom carries one stream at a time.
func (r *RingClipRecorder) Start(entrypointID string) *RingClip {
	if r == nil {
		return nil
	}

	path, ok := r.path(entrypointID)
	if !ok {
		return nil
	}

	writer, err := newClipWriter()
	if err != nil {
		r.logger.Warn("start ring clip", "entrypoint_id", entrypointID, "error", err)
		return nil
	}

	clip := &RingClip{
		recorder: r, entrypointID: entrypointID, path: path,
		packets: make(chan clipPacket, ringClipPacketBufferSize),
		closed:  make(chan struct{}), done: make(chan struct{}),
	}

	r.mu.Lock()
	previous := r.active
	r.active = clip
	r.mu.Unlock()

	previous.Close()

	go clip.run(writer)

	return clip
}

// Open returns the last clip of an entrypoint and the time it was recorded.
func (r *RingClipRecorder) Open(entrypointID string) (*os.File, time.Time, error) {
	if r == nil {
		return nil, time.Time{}, ErrRingClipNotFound
	}

	path, ok := r.path(entrypointID)
	if !ok {
		return nil, time.Time{}, ErrRingClipNotFound
	}

	file, err := os.Open(path) // #nosec G304 -- built from a validated entrypoint id below the data directory.
	if errors.Is(err, os.ErrNotExist) {
		return nil, time.Time{}, ErrRingClipNotFound
	}

	if err != nil {
		return nil, time.Time{}, fmt.Errorf("open ring clip: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, time.Time{}, fmt.Errorf("stat ring clip: %w", err)
	}

	return file, info.ModTime(), nil
}

// RecordedAt is when the last clip of an entrypoint started, zero when there is
// none. It is the file's modification time, so it survives a restart.
func (r *RingClipRecorder) RecordedAt(entrypointID string) time.Time {
	if r == nil {
		return time.Time{}
	}

	return modTime(r.path(entrypointID))
}

func (r *RingClipRecorder) path(entrypointID string) (string, bool) {
	name, ok := entrypointFileName(entrypointID)
	if !ok || r.dir == "" {
		return "", false
	}

	return filepath.Join(r.dir, "clips", "ring", name+".mp4"), true
}

func (r *RingClipRecorder) removeLeftovers() {
	if r.dir == "" {
		return
	}

	leftovers, err := filepath.Glob(filepath.Join(r.dir, "clips", "ring", ringClipTemporaryPattern))
	if err != nil {
		return
	}

	for _, leftover := range leftovers {
		if err := os.Remove(leftover); err != nil {
			r.logger.Warn("remove ring clip leftover", "path", leftover, "error", err)
		}
	}
}

// VideoRTP queues a copy of a video packet. It never blocks the fan-out: a
// packet that finds the queue full is dropped.
func (c *RingClip) VideoRTP(packet *rtp.Packet) {
	if c == nil || packet == nil {
		return
	}

	select {
	case <-c.closed:
		return
	default:
	}

	if c.paused.Load() {
		return
	}

	select {
	case c.packets <- clipPacket{segment: c.segment.Load(), packet: packet.Clone()}:
	default:
	}
}

// Pause makes the clip drop the video until Resume: the call it records has
// ended, but the street panel may call again at once for the same visitor.
// Close still ends a paused clip.
func (c *RingClip) Pause() {
	if c != nil {
		c.paused.Store(true)
	}
}

// Resume makes a paused clip take the video of the repeated call's stream: it
// goes on with that stream's first IDR right after the last frame of the
// first call, so one visit is one clip. It reports false when the clip is
// over, and then the repeated call needs a clip of its own.
func (c *RingClip) Resume() bool {
	if c == nil {
		return false
	}

	select {
	case <-c.closed:
		return false
	default:
	}

	c.segment.Add(1)
	c.paused.Store(false)

	return true
}

// Retarget makes the clip entrypointID's: its ring turned out to be that
// entrypoint's. A clip already written stays where it is.
func (c *RingClip) Retarget(entrypointID string) {
	if c == nil {
		return
	}

	path, ok := c.recorder.path(entrypointID)
	if !ok {
		return
	}

	c.mu.Lock()
	c.entrypointID, c.path = entrypointID, path
	c.mu.Unlock()
}

// target is the entrypoint the clip belongs to and the file it is written to.
func (c *RingClip) target() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.entrypointID, c.path
}

// Close ends the clip: what was recorded is written, or discarded when too
// short. It returns at once.
func (c *RingClip) Close() {
	if c != nil {
		c.closeOnce.Do(func() { close(c.closed) })
	}
}

func (c *RingClip) run(writer *clipWriter) {
	defer close(c.done)
	defer func() { c.finish(writer) }()

	var firstPacket time.Time

	for {
		select {
		case packet := <-c.packets:
			if firstPacket.IsZero() {
				firstPacket = time.Now()
			}

			started := writer.started
			if c.push(&writer, packet) {
				return
			}

			if !started && writer.started {
				entrypointID, _ := c.target()
				c.recorder.logger.Debug("ring clip first keyframe", "entrypoint_id", entrypointID,
					"dropped_access_units", writer.droppedAccessUnits, "since_first_packet", time.Since(firstPacket))
			}
		case <-c.closed:
			// What was queued before the close still belongs to the clip.
			for {
				select {
				case packet := <-c.packets:
					if c.push(&writer, packet) {
						return
					}
				default:
					return
				}
			}
		}
	}
}

// push feeds a packet to the writer and reports whether the clip is over. When
// the repeated call's stream comes in another format, which one track cannot
// carry, the first call's clip is saved and the repeated call goes on as a clip
// of its own.
func (c *RingClip) push(writer **clipWriter, packet clipPacket) bool {
	current := *writer
	if packet.segment != current.segment {
		current.startSegment(packet.segment)
	}

	if !current.push(packet.packet) {
		return false
	}

	if !current.formatChanged {
		return true
	}

	entrypointID, _ := c.target()
	c.recorder.logger.Debug("ring clip not merged; the repeated call's video has another format", "entrypoint_id", entrypointID)

	next := current.successor()
	c.save(current)
	*writer = next

	return next.accessUnit(current.lastTimestamp, current.lastAccessUnit)
}

func (c *RingClip) finish(writer *clipWriter) {
	c.Close()

	recorder := c.recorder

	recorder.mu.Lock()
	if recorder.active == c {
		recorder.active = nil
	}
	recorder.mu.Unlock()

	c.save(writer)
}

// save writes what writer recorded as the entrypoint's clip, or discards it
// when it is too short.
func (c *RingClip) save(writer *clipWriter) {
	recorder := c.recorder
	entrypointID, path := c.target()
	duration := writer.duration()
	if duration < ringClipMinDuration {
		recorder.logger.Debug("ring clip discarded; too short", "entrypoint_id", entrypointID, "duration", duration,
			"rejected_packets", writer.rejectedPackets, "dropped_access_units", writer.droppedAccessUnits)

		return
	}

	if !recorder.hasRoomFor(path, writer.size) {
		return
	}

	if err := writeFileAtomicFunc(path, ringClipTemporaryPattern, writer.recordedAt, writer.marshalTo); err != nil {
		recorder.logger.Warn("publish ring clip", "entrypoint_id", entrypointID, "error", err)
		return
	}

	recorder.logger.Debug("ring clip saved", "entrypoint_id", entrypointID, "duration", duration, "bytes", writer.size,
		"calls", writer.calls+1, "rejected_packets", writer.rejectedPackets, "dropped_access_units", writer.droppedAccessUnits)

	recorder.mu.Lock()
	callback := recorder.onSaved
	recorder.mu.Unlock()

	if callback != nil {
		callback()
	}
}

// hasRoomFor reports whether the flash below path can take a clip of size bytes
// and still keep ringClipFreeSpaceReserve free. When the free space cannot be
// read, the clip is written anyway.
func (r *RingClipRecorder) hasRoomFor(path string, size int) bool {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		r.logger.Warn("create ring clip directory", "path", dir, "error", err)
		return false
	}

	free, err := r.freeSpace(dir)
	if err != nil {
		r.logger.Debug("ring clip free space unknown", "path", dir, "error", err)
		return true
	}

	needed := uint64(size) + ringClipFreeSpaceReserve // #nosec G115 -- size is never negative.
	if free < needed {
		r.logger.Warn("ring clip not saved; not enough free space", "path", dir, "free_bytes", free, "needed_bytes", needed)
		return false
	}

	return true
}

// statfsFreeSpace is the free space available to an unprivileged writer.
func statfsFreeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}

	return uint64(st.Bavail) * uint64(st.Bsize), nil // #nosec G115 -- both are non-negative block counts and sizes.
}

// clipWriter turns the intercom's H.264 RTP into the samples of one clip. One
// goroutine uses it.
type clipWriter struct {
	decoder        *rtph264.Decoder
	sps, pps       []byte
	started        bool
	firstTimestamp uint32
	recordedAt     time.Time
	samples        []clipSample
	size           int
	// segment is the segment of the clip (see RingClip.Resume) the writer
	// takes video from. resuming is set from the start of a later segment
	// until its first IDR, and segmentSPS and segmentPPS are the parameter
	// sets seen in it meanwhile. base is the time in the clip of the
	// segment's first timestamp, firstTimestamp, and maxTicks the length the
	// clip may reach. calls counts the segments that joined the clip.
	segment                uint32
	resuming               bool
	segmentSPS, segmentPPS []byte
	base, maxTicks         int64
	calls                  int
	// formatChanged is set when a later segment's video has other parameter
	// sets: the writer is over, and successor takes the segment on.
	// lastTimestamp and lastAccessUnit are the access unit push decoded last.
	formatChanged  bool
	lastTimestamp  uint32
	lastAccessUnit [][]byte
	// rejectedPackets counts packets the depacketizer refused with an error
	// other than a request for more packets; droppedAccessUnits counts access
	// units left out of the clip. Both help to bring up a new intercom.
	rejectedPackets    int
	droppedAccessUnits int
}

type clipSample struct {
	pts     int64
	payload []byte
	idr     bool
}

func newClipWriter() (*clipWriter, error) {
	decoder := &rtph264.Decoder{PacketizationMode: 1}
	if err := decoder.Init(); err != nil {
		return nil, fmt.Errorf("init H.264 depacketizer: %w", err)
	}

	return &clipWriter{decoder: decoder, maxTicks: ringClipMaxTicks}, nil
}

// startSegment makes the writer take the video of another stream: a new
// depacketizer, and, once the clip has started, the wait for an IDR.
func (w *clipWriter) startSegment(segment uint32) {
	w.segment = segment

	decoder := &rtph264.Decoder{PacketizationMode: 1}
	if err := decoder.Init(); err == nil {
		w.decoder = decoder
	}

	if w.started {
		w.resuming = true
		w.segmentSPS, w.segmentPPS = nil, nil
	}
}

// successor is a new writer for the segment this one could not take: it
// starts from the access unit that showed the change.
func (w *clipWriter) successor() *clipWriter {
	next := &clipWriter{decoder: w.decoder, segment: w.segment, sps: w.sps, pps: w.pps, maxTicks: ringClipMaxTicks}
	if w.segmentSPS != nil {
		next.sps = w.segmentSPS
	}

	if w.segmentPPS != nil {
		next.pps = w.segmentPPS
	}

	return next
}

// end is the time in the clip right after its last sample.
func (w *clipWriter) end() int64 {
	n := len(w.samples)
	if n == 0 {
		return 0
	}

	return w.samples[n-1].pts + w.sampleDuration(n-1)
}

// push adds a packet and reports whether the clip is complete.
func (w *clipWriter) push(packet *rtp.Packet) bool {
	accessUnit, err := w.decoder.Decode(packet)
	if err != nil {
		// More packets needed, a fragment without its start, or a broken access
		// unit: none ends the clip, the next access unit may be fine.
		if !errors.Is(err, rtph264.ErrMorePacketsNeeded) {
			w.rejectedPackets++
		}

		return false
	}

	w.lastTimestamp, w.lastAccessUnit = packet.Timestamp, accessUnit

	return w.accessUnit(packet.Timestamp, accessUnit)
}

// accessUnit adds one access unit and reports whether the clip is complete.
func (w *clipWriter) accessUnit(timestamp uint32, accessUnit [][]byte) bool {
	var sps, pps []byte

	idr := false
	nalus := make([][]byte, 0, len(accessUnit))

	for _, nalu := range accessUnit {
		if len(nalu) == 0 {
			continue
		}

		switch h264.NALUType(nalu[0] & 0x1f) {
		case h264.NALUTypeSPS:
			sps = nalu
		case h264.NALUTypePPS:
			pps = nalu
		case h264.NALUTypeAccessUnitDelimiter:
		case h264.NALUTypeIDR:
			idr = true
			nalus = append(nalus, nalu)
		default:
			nalus = append(nalus, nalu)
		}
	}

	if !w.started {
		// The SDP carries no sprop-parameter-sets: SPS and PPS come in band.
		if sps != nil {
			w.sps = bytes.Clone(sps)
		}

		if pps != nil {
			w.pps = bytes.Clone(pps)
		}

		if !idr || w.sps == nil || w.pps == nil {
			w.droppedAccessUnits++
			return false
		}

		w.started = true
		w.firstTimestamp = timestamp
		w.recordedAt = time.Now()
	} else if w.resuming {
		if !w.resume(timestamp, sps, pps, idr) {
			return w.formatChanged
		}
	} else if sps != nil && !bytes.Equal(sps, w.sps) {
		// The stream changed format: one track cannot carry both.
		return true
	}

	if len(nalus) == 0 {
		w.droppedAccessUnits++
		return false
	}

	// A signed difference keeps the order across a timestamp wrap.
	pts := w.base + int64(int32(timestamp-w.firstTimestamp)) // #nosec G115 -- intentional wrap-around.
	if pts >= w.maxTicks {
		return true
	}

	n := len(w.samples)
	if n > 0 && pts < w.samples[n-1].pts {
		w.droppedAccessUnits++
		return false
	}

	payload, err := h264.AVCC(nalus).Marshal()
	if err != nil {
		w.droppedAccessUnits++
		return false
	}

	if w.size+len(payload) > ringClipMaxBytes {
		return true
	}

	// Two access units with one timestamp are one frame split by the camera:
	// they share a sample.
	if n > 0 && pts == w.samples[n-1].pts {
		last := &w.samples[n-1]
		last.payload = append(last.payload, payload...)
		last.idr = last.idr || idr
		w.size += len(payload)

		return false
	}

	w.samples = append(w.samples, clipSample{pts: pts, payload: payload, idr: idr})
	w.size += len(payload)

	return false
}

// resume waits, at the start of a later segment, for its first IDR, and
// reports whether the access unit goes into the clip. That IDR comes right
// after the clip's last frame: the gap between the two streams is left out.
func (w *clipWriter) resume(timestamp uint32, sps, pps []byte, idr bool) bool {
	if sps != nil {
		w.segmentSPS = bytes.Clone(sps)
	}

	if pps != nil {
		w.segmentPPS = bytes.Clone(pps)
	}

	if !idr {
		w.droppedAccessUnits++
		return false
	}

	if (w.segmentSPS != nil && !bytes.Equal(w.segmentSPS, w.sps)) || (w.segmentPPS != nil && !bytes.Equal(w.segmentPPS, w.pps)) {
		w.formatChanged = true
		return false
	}

	w.resuming = false
	w.base, w.firstTimestamp = w.end(), timestamp
	w.maxTicks = ringClipMergedMaxTicks
	w.calls++

	return true
}

// sampleDuration is the gap to the next sample; the last repeats the one before.
func (w *clipWriter) sampleDuration(i int) int64 {
	switch {
	case i+1 < len(w.samples):
		return w.samples[i+1].pts - w.samples[i].pts
	case i > 0:
		return w.samples[i].pts - w.samples[i-1].pts
	default:
		return ringClipDefaultSampleDuration
	}
}

func (w *clipWriter) duration() time.Duration {
	n := len(w.samples)
	if n == 0 {
		return 0
	}

	return ticksToDuration(w.end())
}

// marshalTo writes the clip as an MP4 to dst.
func (w *clipWriter) marshalTo(dst io.Writer) error {
	samples := make([]*pmp4.Sample, len(w.samples))
	for i, sample := range w.samples {
		samples[i] = &pmp4.Sample{
			Duration:        uint32(w.sampleDuration(i)), // #nosec G115 -- bounded by ringClipMergedMaxTicks.
			IsNonSyncSample: !sample.idr,
			PayloadSize:     uint32(len(sample.payload)), // #nosec G115 -- bounded by ringClipMaxBytes.
			GetPayload:      func() ([]byte, error) { return sample.payload, nil },
		}
	}

	presentation := pmp4.Presentation{Tracks: []*pmp4.Track{{
		ID:        1,
		TimeScale: ringClipTimescale,
		Codec:     &codecs.H264{SPS: w.sps, PPS: w.pps},
		Samples:   samples,
	}}}

	if err := presentation.Marshal(dst); err != nil {
		return fmt.Errorf("marshal ring clip: %w", err)
	}

	return nil
}

func ticksToDuration(ticks int64) time.Duration {
	return time.Duration(ticks) * time.Second / ringClipTimescale
}
