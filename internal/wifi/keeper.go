package wifi

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Choices for the power save the keeper holds. Unset leaves the driver's own
// setting alone.
const (
	ChoiceUnset = ""
	ChoiceOn    = "on"
	ChoiceOff   = "off"
)

// DefaultCheckInterval is how often the keeper reads the interface back. A
// read is one netlink request, and it catches a driver that turns power save
// back on, for instance after the interface reconnects.
const DefaultCheckInterval = 5 * time.Minute

// PowerSaver reads and sets the power save of an interface; *Client is one.
type PowerSaver interface {
	PowerSave(iface string) (bool, error)
	SetPowerSave(iface string, enabled bool) error
}

// Status is what the keeper last read from the interface.
type Status struct {
	Interface string `json:"interface"`
	PowerSave bool   `json:"power_save"`
	// Choice is the saved choice: "", "on" or "off".
	Choice string `json:"choice"`
}

// KeeperConfig wires a Keeper.
type KeeperConfig struct {
	Interface string
	Driver    PowerSaver
	// Choice returns the saved choice.
	Choice func() string
	// Save stores a new choice.
	Save func(choice string) error
	// Changed is called after the state read from the interface changes.
	Changed  func()
	Interval time.Duration
	Logger   *slog.Logger
}

// Keeper keeps the saved power save choice applied to the Wi-Fi interface:
// when the companion starts and every Interval after that. With no saved
// choice it only reports the interface's state.
type Keeper struct {
	cfg KeeperConfig

	mu        sync.Mutex
	known     bool
	powerSave bool
	usable    bool
}

// NewKeeper returns a keeper; nothing runs until Run.
func NewKeeper(cfg KeeperConfig) *Keeper {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultCheckInterval
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}

	return &Keeper{cfg: cfg, usable: true}
}

// Status returns the last state read, and false while there is none or the
// interface does not support power save requests.
func (k *Keeper) Status() (Status, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if !k.known || !k.usable {
		return Status{}, false
	}

	return Status{Interface: k.cfg.Interface, PowerSave: k.powerSave, Choice: k.cfg.Choice()}, true
}

// Run applies the saved choice now and again every Interval, until ctx ends
// or the interface turns out not to support power save requests.
func (k *Keeper) Run(ctx context.Context) {
	ticker := time.NewTicker(k.cfg.Interval)
	defer ticker.Stop()

	for {
		if !k.reconcile() {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Set saves a choice of power save on or off and applies it at once.
func (k *Keeper) Set(enabled bool) error {
	choice := ChoiceOff
	if enabled {
		choice = ChoiceOn
	}

	// Saved first: if applying fails, the next check tries again.
	if err := k.cfg.Save(choice); err != nil {
		return err
	}

	if err := k.cfg.Driver.SetPowerSave(k.cfg.Interface, enabled); err != nil {
		return err
	}

	k.cfg.Logger.Info("wifi power save set", "interface", k.cfg.Interface, "power_save", choice)
	k.reconcile()

	return nil
}

// reconcile reads the interface, applies the saved choice when they differ
// and records the result. It returns false when the interface does not
// support power save requests, so there is nothing left to keep.
func (k *Keeper) reconcile() bool {
	on, err := k.cfg.Driver.PowerSave(k.cfg.Interface)
	if errors.Is(err, ErrUnsupported) {
		k.cfg.Logger.Info("wifi power save is not supported; not managing it", "interface", k.cfg.Interface, "error", err)
		k.record(false, false, false)

		return false
	}

	if err != nil {
		k.cfg.Logger.Warn("wifi power save read failed", "interface", k.cfg.Interface, "error", err)
		k.record(false, false, true)

		return true
	}

	if want, managed := wanted(k.cfg.Choice()); managed && on != want {
		if err := k.cfg.Driver.SetPowerSave(k.cfg.Interface, want); err != nil {
			k.cfg.Logger.Warn("wifi power save out of sync and could not be applied", "interface", k.cfg.Interface, "power_save", on, "want", want, "error", err)
		} else {
			k.cfg.Logger.Info("wifi power save was out of sync; applied the saved choice", "interface", k.cfg.Interface, "was", on, "now", want)
			on = want
		}
	}

	k.record(true, on, true)

	return true
}

func (k *Keeper) record(known, powerSave, usable bool) {
	k.mu.Lock()
	changed := k.known != known || k.powerSave != powerSave || k.usable != usable
	k.known, k.powerSave, k.usable = known, powerSave, usable
	k.mu.Unlock()

	if changed {
		k.cfg.Changed()
	}
}

func wanted(choice string) (bool, bool) {
	switch choice {
	case ChoiceOn:
		return true, true
	case ChoiceOff:
		return false, true
	default:
		return false, false
	}
}
