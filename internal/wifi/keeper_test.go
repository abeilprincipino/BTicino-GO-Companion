package wifi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeDriver struct {
	mu       sync.Mutex
	on       bool
	readErr  error
	setErr   error
	sets     []bool
	setCalls int
}

func (f *fakeDriver) PowerSave(string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.on, f.readErr
}

func (f *fakeDriver) SetPowerSave(_ string, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.setCalls++
	if f.setErr != nil {
		return f.setErr
	}

	f.sets = append(f.sets, enabled)
	f.on = enabled

	return nil
}

func newTestKeeper(driver *fakeDriver, choice *string, changed *int) *Keeper {
	return NewKeeper(KeeperConfig{
		Interface: "wlan0",
		Driver:    driver,
		Choice:    func() string { return *choice },
		Save:      func(c string) error { *choice = c; return nil },
		Changed:   func() { *changed++ },
	})
}

func TestKeeperAppliesSavedChoiceWhenOutOfSync(t *testing.T) {
	driver := &fakeDriver{on: true}
	choice := ChoiceOff
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)

	if !keeper.reconcile() {
		t.Fatal("reconcile stopped")
	}

	if len(driver.sets) != 1 || driver.sets[0] {
		t.Fatalf("sets = %v, want [false]", driver.sets)
	}

	status, ok := keeper.Status()
	if !ok || status.PowerSave || status.Choice != ChoiceOff || status.Interface != "wlan0" {
		t.Fatalf("Status() = %+v, %t", status, ok)
	}

	if changed != 1 {
		t.Fatalf("changed = %d, want 1", changed)
	}

	// In sync now: a second check changes nothing.
	keeper.reconcile()

	if len(driver.sets) != 1 || changed != 1 {
		t.Fatalf("second check: sets = %v, changed = %d", driver.sets, changed)
	}
}

func TestKeeperLeavesTheDriverAloneWithoutAChoice(t *testing.T) {
	driver := &fakeDriver{on: true}
	choice := ChoiceUnset
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)

	keeper.reconcile()

	if driver.setCalls != 0 {
		t.Fatalf("set called %d times without a choice", driver.setCalls)
	}

	status, ok := keeper.Status()
	if !ok || !status.PowerSave || status.Choice != ChoiceUnset {
		t.Fatalf("Status() = %+v, %t", status, ok)
	}
}

func TestKeeperSetSavesThenApplies(t *testing.T) {
	driver := &fakeDriver{on: true}
	choice := ChoiceUnset
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)
	keeper.reconcile()

	if err := keeper.Set(false); err != nil {
		t.Fatal(err)
	}

	if choice != ChoiceOff || driver.on {
		t.Fatalf("choice = %q, on = %t", choice, driver.on)
	}

	status, _ := keeper.Status()
	if status.PowerSave || status.Choice != ChoiceOff {
		t.Fatalf("Status() = %+v", status)
	}
}

func TestKeeperSetKeepsTheChoiceWhenApplyingFails(t *testing.T) {
	driver := &fakeDriver{on: true, setErr: errors.New("busy")}
	choice := ChoiceUnset
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)

	if err := keeper.Set(false); err == nil {
		t.Fatal("Set() succeeded with a failing driver")
	}

	if choice != ChoiceOff {
		t.Fatalf("choice = %q, want it saved for the next check", choice)
	}
}

func TestKeeperStopsWhenUnsupported(t *testing.T) {
	driver := &fakeDriver{readErr: ErrUnsupported}
	choice := ChoiceOff
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)

	done := make(chan struct{})
	go func() {
		keeper.Run(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run() kept going on an unsupported interface")
	}

	if _, ok := keeper.Status(); ok {
		t.Fatal("Status() reported an unsupported interface")
	}
}

func TestKeeperHidesStatusWhileReadsFail(t *testing.T) {
	driver := &fakeDriver{readErr: errors.New("timeout")}
	choice := ChoiceOff
	changed := 0
	keeper := newTestKeeper(driver, &choice, &changed)

	if !keeper.reconcile() {
		t.Fatal("a transient error stopped the keeper")
	}

	if _, ok := keeper.Status(); ok {
		t.Fatal("Status() reported a state it could not read")
	}

	driver.readErr = nil
	keeper.reconcile()

	if _, ok := keeper.Status(); !ok {
		t.Fatal("Status() still hidden after a good read")
	}
}
