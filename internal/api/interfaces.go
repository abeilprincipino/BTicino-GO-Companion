package api

import (
	"bticino-go-companion/internal/core"
	"bticino-go-companion/internal/media"
	"bticino-go-companion/internal/system"
	"bticino-go-companion/internal/wifi"
	"context"
	"os"
	"time"
)

type EntrypointControl interface {
	Unlock(ctx context.Context, id core.EntrypointID) error
}

type AudioControl interface {
	Mute(ctx context.Context) error
	Unmute(ctx context.Context) error
}

type VoicemailControl interface {
	Enable(ctx context.Context) error
	Disable(ctx context.Context) error
}

type RuntimeControl interface {
	Reboot(ctx context.Context) error
	RebootAvailable() bool
	ServiceAvailable(service string) bool
	Restart(ctx context.Context, service string) error
	Status(ctx context.Context, service string) (system.ServiceStatus, error)
}

type UpdateControl interface {
	Status(ctx context.Context) (system.UpdateStatus, error)
	Check(ctx context.Context) (system.UpdateStatus, error)
	Stage(ctx context.Context) (system.UpdateStatus, error)
	Install(ctx context.Context) (system.UpdateStatus, error)
}

type WebRTCControl interface {
	Offer(ctx context.Context, sessionID, entrypointID, offerSDP string, iceServers []media.ICEServer, trickle *media.OfferTrickle) (string, error)
	AddICECandidate(sessionID string, candidate media.ICECandidate) error
	Close(sessionID string) error
	Leave(sessionID string) error
}

type SnapshotControl interface {
	Latest(entrypointID string) ([]byte, error)
	LatestRing(entrypointID string) ([]byte, error)
	UpdatedAt(entrypointID string) (latest, ring time.Time)
}

// RingClipControl serves the clip recorded at the last doorbell ring. See
// docs/superpowers/specs/2026-10-26-ring-clip-design.md.
type RingClipControl interface {
	Open(entrypointID string) (*os.File, time.Time, error)
	RecordedAt(entrypointID string) time.Time
}

type CallControl interface {
	Answer(ctx context.Context) error
	Hangup(ctx context.Context) error
}

// WiFiControl keeps the power save of the intercom's Wi-Fi interface; see
// internal/wifi.
type WiFiControl interface {
	// Status is the state last read, false when there is no interface that
	// supports power save requests.
	Status() (wifi.Status, bool)
	// Set saves the choice and applies it.
	Set(enabled bool) error
}

// GUIRingerControl answers the intercom display's own requests for the ringer
// mute; see internal/guiringer.
type GUIRingerControl interface {
	// Next takes what the display shows and returns what it should show, at
	// once or after a long poll.
	Next(ctx context.Context, shown bool) bool
}
