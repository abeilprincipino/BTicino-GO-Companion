package config

import (
	"bticino-go-companion/internal/storage"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultPath       = "/home/bticino/cfg/extra/companion/config.yaml"
	defaultLogLevel   = "info"
	defaultEntrypoint = "main"
)

const (
	UpdateChannelStable = "stable"
	UpdateChannelBeta   = "beta"
)

const (
	UnlockModeDoor      = "door"
	UnlockModeAuxiliary = "auxiliary"

	// Keep the original pulse and leave time for both acknowledgements within
	// the OpenWebNet control session's three-second deadline.
	DefaultUnlockDurationMS = 2000
	MaxUnlockDurationMS     = 2000
	// DefaultRingAttributionMaxWaitMS caps how long a ring is kept from Home
	// Assistant and HomeKit while the intercom names the external unit that
	// rang; MinRingAttributionMaxWaitMS and MaxRingAttributionMaxWaitMS bound a
	// cap the user sets.
	DefaultRingAttributionMaxWaitMS = 1000
	MinRingAttributionMaxWaitMS     = 100
	MaxRingAttributionMaxWaitMS     = 5000
)

var (
	ErrMissingMetadata   = errors.New("missing device metadata")
	ErrConfigExists      = errors.New("config already exists")
	ErrInvalidHomeKitPIN = errors.New("invalid homekit pin")
)

type Config struct {
	Companion Companion `yaml:"companion"`
	Auth      Auth      `yaml:"auth"`
	WebUI     WebUI     `yaml:"webui"`
	Logging   Logging   `yaml:"logging"`
	System    System    `yaml:"system"`
	HomeKit   HomeKit   `yaml:"homekit"`
}

type PairingState string

const (
	PairingStateSetupRequired PairingState = "setup_required"
	PairingStateClaimable     PairingState = "claimable"
	PairingStateClaimed       PairingState = "claimed"
	PairingStateError         PairingState = "error"
)

type Companion struct {
	DeviceID    string       `yaml:"-"`
	Model       string       `yaml:"-"`
	Entrypoints []Entrypoint `yaml:"entrypoints"`
	SIP         SIP          `yaml:"sip"`
}

type Entrypoint struct {
	ID               string       `yaml:"id" json:"id"`
	Label            string       `yaml:"label" json:"label"`
	DevAddr          string       `yaml:"devaddr" json:"devaddr"`
	Capabilities     Capabilities `yaml:"capabilities" json:"capabilities"`
	UnlockMode       string       `yaml:"unlock_mode,omitempty" json:"unlock_mode,omitempty"`
	UnlockDurationMS int          `yaml:"unlock_duration_ms,omitempty" json:"unlock_duration_ms,omitempty"`
	// IgnoreRepeatRing hides the call some street panels make again by
	// themselves a moment after ending an unanswered one, and declines it when
	// the door was already opened. See docs/superpowers/specs/2026-11-22-repeat-ring-design.md.
	IgnoreRepeatRing bool `yaml:"ignore_repeat_ring,omitempty" json:"ignore_repeat_ring,omitempty"`
}

type Capabilities struct {
	Stream bool `yaml:"stream" json:"stream"`
	Unlock bool `yaml:"unlock" json:"unlock"`
	Ring   bool `yaml:"ring" json:"ring"`
}

// SIP holds the companion's SIP identity. Defaults reproduce the values that
// were hardcoded before inbound calls were supported, so existing
// installations behave identically until Inbound is enabled.
type SIP struct {
	From      string `yaml:"from"`
	AuthUser  string `yaml:"auth_user"`
	AuthPass  string `yaml:"auth_pass"`
	Listen    string `yaml:"listen"`
	Transport string `yaml:"transport"`
	Domain    string `yaml:"domain"`
	Inbound   bool   `yaml:"inbound"`
}

type Auth struct {
	PairingState    PairingState `yaml:"pairing_state"`
	InstanceID      string       `yaml:"instance_id"`
	BearerTokenHash string       `yaml:"bearer_token_hash"`
}

type Logging struct {
	Level string `yaml:"level"`
}

type WebUI struct {
	AdminUsername     string `yaml:"admin_username"`
	AdminPasswordHash string `yaml:"admin_password_hash"`
	SessionSecret     string `yaml:"session_secret"`
}

type System struct {
	RebootEnabled   bool               `yaml:"reboot_enabled"`
	UpdateEnabled   bool               `yaml:"update_enabled"`
	UpdateExposed   bool               `yaml:"update_exposed"`
	UpdateChannel   string             `yaml:"update_channel"`
	Services        map[string]Service `yaml:"services"`
	RingAttribution RingAttribution    `yaml:"ring_attribution"`
	WiFi            WiFi               `yaml:"wifi"`
}

// RingAttribution lets the companion learn, on an installation with several
// doorbells, how long the intercom takes to name the external unit that rang
// when the ring frame carries another unit's address, and hold the ring that
// long, up to MaxWaitMS, before reporting it. It is off by default.
type RingAttribution struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled"`
	// MaxWaitMS is the cap; 0 means DefaultRingAttributionMaxWaitMS.
	MaxWaitMS int `yaml:"max_wait_ms,omitempty" json:"max_wait_ms"`
}

// MaxWait is the cap in effect.
func (r RingAttribution) MaxWait() time.Duration {
	if r.MaxWaitMS == 0 {
		return DefaultRingAttributionMaxWaitMS * time.Millisecond
	}

	return time.Duration(r.MaxWaitMS) * time.Millisecond
}

// Wi-Fi power save choices. WiFiPowerSaveUnset leaves the driver's own
// setting alone; the other two are kept applied by the companion.
const (
	WiFiPowerSaveUnset = ""
	WiFiPowerSaveOn    = "on"
	WiFiPowerSaveOff   = "off"
)

// WiFi holds the settings the companion keeps applied to the intercom's
// Wi-Fi interface.
type WiFi struct {
	// PowerSave is WiFiPowerSaveUnset, WiFiPowerSaveOn or WiFiPowerSaveOff.
	PowerSave string `yaml:"power_save,omitempty" json:"power_save"`
}

type persistedAuth struct {
	HomeAssistant Auth  `yaml:"home_assistant"`
	WebUI         WebUI `yaml:"webui"`
}

type persistedSystem struct {
	Reboot struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"reboot"`
	Updates  persistedUpdates   `yaml:"updates"`
	Services map[string]Service `yaml:"services"`
	// RingAttribution is left out while it has its default values, so a
	// config.yaml stays readable by builds older than it.
	RingAttribution RingAttribution `yaml:"ring_attribution,omitempty"`
	// WiFi is left out while it has its default values, so a config.yaml
	// stays readable by builds older than it.
	WiFi WiFi `yaml:"wifi,omitempty"`
}

// persistedUpdates omits a stable channel: the loader rejects unknown keys, so
// writing it would make the config unreadable for builds older than channels.
type persistedUpdates struct {
	Enabled bool   `yaml:"enabled"`
	Exposed bool   `yaml:"exposed"`
	Channel string `yaml:"channel,omitempty"`
}

type Service struct {
	Enabled bool `yaml:"enabled"`
	Exposed bool `yaml:"exposed"`
}

type HomeKit struct {
	Enabled bool   `yaml:"enabled"`
	PIN     string `yaml:"pin"`
	SetupID string `yaml:"setup_id"`
	Name    string `yaml:"name"`
}

// persistedConfig defines the on-disk boundary. Device metadata is refreshed at
// startup and must never be written to config.yaml.
type persistedConfig struct {
	Companion persistedCompanion `yaml:"companion"`
	Logging   Logging            `yaml:"logging"`
	Auth      persistedAuth      `yaml:"auth"`
	System    persistedSystem    `yaml:"system"`
	HomeKit   HomeKit            `yaml:"homekit"`
}

type persistedCompanion struct {
	Entrypoints []Entrypoint `yaml:"entrypoints"`
	SIP         SIP          `yaml:"sip"`
}

type Metadata struct {
	Model string
	MAC   string
}

type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func Create(path string, metadata Metadata) (Config, error) {
	if err := validateMetadata(metadata); err != nil {
		return Config{}, err
	}

	cfg, err := Default(metadata)
	if err != nil {
		return Config{}, err
	}

	if err := saveNew(path, cfg); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func Open(path string) (*Store, error) {
	cfg, err := Load(path)
	if err != nil {
		return nil, err
	}

	return &Store{path: path, cfg: cfg}, nil
}

func Default(metadata Metadata) (Config, error) {
	if err := validateMetadata(metadata); err != nil {
		return Config{}, err
	}

	instanceID, err := RandomHex(16)
	if err != nil {
		return Config{}, fmt.Errorf("generate pairing instance id: %w", err)
	}

	cfg := Config{
		Companion: Companion{
			Entrypoints: []Entrypoint{{
				ID:      defaultEntrypoint,
				Label:   "Main Gate",
				DevAddr: "20",
				Capabilities: Capabilities{
					Stream: true,
					Unlock: true,
					Ring:   true,
				},
			}},
			SIP: SIP{
				From:      "companion@127.0.0.1:5070",
				AuthUser:  "",
				AuthPass:  "",
				Listen:    "127.0.0.1:5070",
				Transport: "tcp",
				Domain:    "",
				Inbound:   false,
			},
		},
		Auth: Auth{
			PairingState:    PairingStateSetupRequired,
			InstanceID:      instanceID,
			BearerTokenHash: "",
		},
		Logging: Logging{Level: defaultLogLevel},
		WebUI: WebUI{
			AdminUsername:     "",
			AdminPasswordHash: "",
			SessionSecret:     "",
		},
		System: System{
			RebootEnabled: true,
			UpdateEnabled: true,
			UpdateExposed: false,
			UpdateChannel: UpdateChannelStable,
			Services: map[string]Service{
				"companion": {Enabled: true, Exposed: true},
				"dropbear":  {Enabled: true, Exposed: true},
			},
		},
		HomeKit: HomeKit{
			Enabled: false,
			Name:    "BTicino Companion",
		},
	}
	if err := ApplyMetadata(&cfg, metadata); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// ApplyMetadata adds intercom facts discovered at runtime without persisting them.
func ApplyMetadata(cfg *Config, metadata Metadata) error {
	if err := validateMetadata(metadata); err != nil {
		return err
	}

	cfg.Companion.Model = metadata.Model
	cfg.Companion.DeviceID = strings.ToLower(strings.ReplaceAll(metadata.Model, " ", "-")) + "-" + strings.ReplaceAll(strings.ToLower(metadata.MAC), ":", "")

	return nil
}

func Load(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer file.Close() //nolint:errcheck // close error not meaningful for read-only handle

	var persisted persistedConfig

	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)

	if err := decoder.Decode(&persisted); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}

	cfg := Config{
		Companion: Companion{
			Entrypoints: persisted.Companion.Entrypoints,
			SIP:         persisted.Companion.SIP,
		},
		Auth:    persisted.Auth.HomeAssistant,
		WebUI:   persisted.Auth.WebUI,
		Logging: persisted.Logging,
		System:  System{RebootEnabled: persisted.System.Reboot.Enabled, UpdateEnabled: persisted.System.Updates.Enabled, UpdateExposed: persisted.System.Updates.Exposed, UpdateChannel: persisted.System.Updates.Channel, Services: persisted.System.Services, RingAttribution: persisted.System.RingAttribution, WiFi: persisted.System.WiFi},
		HomeKit: persisted.HomeKit,
	}

	if cfg.System.UpdateChannel == "" {
		cfg.System.UpdateChannel = UpdateChannelStable
	}

	if err := ensureSingleDocument(decoder); err != nil {
		return Config{}, err
	}

	if err := Validate(cfg); err != nil {
		return Config{}, err
	}

	applySIPDefaults(&cfg.Companion.SIP)

	return cfg, nil
}

// applySIPDefaults fills in the values that were hardcoded before inbound
// calls were supported, so config.yaml files written before this section
// existed keep behaving identically instead of picking up empty SIP settings.
func applySIPDefaults(sip *SIP) {
	if strings.TrimSpace(sip.From) == "" {
		sip.From = "companion@127.0.0.1:5070"
	}

	if strings.TrimSpace(sip.Listen) == "" {
		sip.Listen = "127.0.0.1:5070"
	}

	if strings.TrimSpace(sip.Transport) == "" {
		sip.Transport = "tcp"
	}
}

// sipSectionProbe mirrors just enough of the on-disk layout to tell whether a
// document already carries companion.sip. The pointer is the whole point: it
// stays nil exactly when the key is absent.
type sipSectionProbe struct {
	Companion struct {
		SIP *SIP `yaml:"sip"`
	} `yaml:"companion"`
}

// sipSectionPersisted reports whether path stores a companion.sip section. A
// decoded Config cannot answer this: applySIPDefaults fills From, Listen and
// Transport in memory and Inbound's zero value is already false, so a file
// written before the section existed is indistinguishable from one that stores
// the defaults. Only the document itself carries the signal.
func sipSectionPersisted(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open config: %w", err)
	}
	defer file.Close() //nolint:errcheck // close error not meaningful for read-only handle

	var probe sipSectionProbe

	// KnownFields stays off on purpose: the probe asks about one key and must
	// ignore every other field in the document.
	if err := yaml.NewDecoder(file).Decode(&probe); err != nil {
		return false, fmt.Errorf("decode config: %w", err)
	}

	return probe.Companion.SIP != nil, nil
}

// EnsureSIPSection persists the companion.sip section on installations whose
// config.yaml predates it, so the section exists on disk for the installer to
// enable. It writes at most once: nothing is written when the section is
// already stored. Inbound is always persisted as false because the migration
// must not change behaviour — only the installer turns inbound on. Reports
// whether the file was rewritten.
func (s *Store) EnsureSIPSection() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	persisted, err := sipSectionPersisted(s.path)
	if err != nil {
		return false, fmt.Errorf("probe sip section: %w", err)
	}

	if persisted {
		return false, nil
	}

	next := clone(s.cfg)
	next.Companion.SIP.Inbound = false

	if err := save(s.path, next, false); err != nil {
		return false, fmt.Errorf("persist sip section: %w", err)
	}

	s.cfg = next

	return true, nil
}

func (s *Store) Snapshot() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return clone(s.cfg)
}

func (s *Store) Update(update func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := clone(s.cfg)
	if err := update(&next); err != nil {
		return err
	}

	if err := Validate(next); err != nil {
		return err
	}

	// Only an edit of the entrypoints is held to the rule, so an older config
	// that breaks it can still save pairing, HomeKit or any other section.
	if !slices.Equal(s.cfg.Companion.Entrypoints, next.Companion.Entrypoints) {
		assignDefaultDoorbell(next.Companion.Entrypoints)

		if err := validateDoorbells(next.Companion.Entrypoints); err != nil {
			return err
		}
	}

	if err := save(s.path, next, false); err != nil {
		return err
	}

	s.cfg = next

	return nil
}

// ApplyMetadata adds intercom facts to the in-memory configuration only.
func (s *Store) ApplyMetadata(metadata Metadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return ApplyMetadata(&s.cfg, metadata)
}

// DoorbellEntrypoint returns the entrypoint every ring and inbound call belongs
// to when there is a single doorbell: the only one that can stream, since the
// call is only useful where its picture is, or else the only one that can ring.
// It reports false when neither is unique, as with one doorbell per external
// unit, and the caller must then fall back to the frame address.
func DoorbellEntrypoint(entrypoints []Entrypoint) (Entrypoint, bool) {
	for _, capable := range []func(Capabilities) bool{
		func(c Capabilities) bool { return c.Stream },
		func(c Capabilities) bool { return c.Ring },
	} {
		var (
			found Entrypoint
			count int
		)

		for _, entrypoint := range entrypoints {
			if capable(entrypoint.Capabilities) {
				found = entrypoint
				count++
			}
		}

		if count == 1 {
			return found, true
		}

		if count > 1 {
			return Entrypoint{}, false
		}
	}

	return Entrypoint{}, false
}

// ErrSplitDoorbell rejects ring without stream or stream without ring: the
// ringing preview adopts the call of the entrypoint it streams, so the two
// only work together.
var ErrSplitDoorbell = errors.New("stream and ring must be enabled together")

// DefaultDoorbellDevAddr is the address of the main external unit on a BTicino
// installation, the one the seeded entrypoint uses.
const DefaultDoorbellDevAddr = "20"

// assignDefaultDoorbell makes the entrypoint at DefaultDoorbellDevAddr the
// doorbell when an edit leaves no entrypoint able to stream, so a save never
// drops the camera and the ring by accident. It changes nothing when no
// entrypoint has that address.
func assignDefaultDoorbell(entrypoints []Entrypoint) {
	for _, entrypoint := range entrypoints {
		if entrypoint.Capabilities.Stream {
			return
		}
	}

	for i := range entrypoints {
		if strings.TrimSpace(entrypoints[i].DevAddr) == DefaultDoorbellDevAddr {
			entrypoints[i].Capabilities.Stream = true
			entrypoints[i].Capabilities.Ring = true

			return
		}
	}
}

// validateDoorbells runs on save only, not in Validate: a config.yaml written
// before the rule existed must still load. More than one entrypoint may be a
// doorbell, one per external unit with a camera: the stream coordinator serves
// one of them at a time, and a ring goes to the one whose address the ring
// frame carries.
func validateDoorbells(entrypoints []Entrypoint) error {
	for _, entrypoint := range entrypoints {
		if entrypoint.Capabilities.Stream != entrypoint.Capabilities.Ring {
			return fmt.Errorf("entrypoint %q: %w", entrypoint.ID, ErrSplitDoorbell)
		}
	}

	return nil
}

func Validate(cfg Config) error {
	if cfg.Logging.Level != "debug" && cfg.Logging.Level != "info" && cfg.Logging.Level != "warn" && cfg.Logging.Level != "error" {
		return fmt.Errorf("invalid log level %q", cfg.Logging.Level)
	}

	if !validPairingState(cfg.Auth.PairingState) {
		return fmt.Errorf("invalid pairing state %q", cfg.Auth.PairingState)
	}

	if !validInstanceID(cfg.Auth.InstanceID) {
		return errors.New("pairing instance id must be a 32-character hexadecimal value")
	}

	if cfg.Auth.BearerTokenHash != "" && !validBearerTokenHash(cfg.Auth.BearerTokenHash) {
		return errors.New("bearer token hash must be a SHA-256 hexadecimal value")
	}

	if cfg.Auth.PairingState == PairingStateClaimed && cfg.Auth.BearerTokenHash == "" {
		return errors.New("claimed pairing state requires a bearer token hash")
	}

	if cfg.Auth.PairingState != PairingStateClaimed && cfg.Auth.BearerTokenHash != "" {
		return errors.New("unclaimed pairing state must not contain a bearer token hash")
	}

	if len(cfg.Companion.Entrypoints) == 0 {
		return errors.New("at least one entrypoint is required")
	}

	seen := map[string]struct{}{}

	for _, entrypoint := range cfg.Companion.Entrypoints {
		if strings.TrimSpace(entrypoint.ID) == "" || strings.TrimSpace(entrypoint.Label) == "" || strings.TrimSpace(entrypoint.DevAddr) == "" {
			return errors.New("entrypoint id, label, and devaddr are required")
		}

		if _, ok := seen[entrypoint.ID]; ok {
			return fmt.Errorf("duplicate entrypoint id %q", entrypoint.ID)
		}

		switch entrypoint.UnlockMode {
		case "", UnlockModeDoor, UnlockModeAuxiliary:
		default:
			return fmt.Errorf("entrypoint %q: invalid unlock mode %q", entrypoint.ID, entrypoint.UnlockMode)
		}

		if entrypoint.UnlockDurationMS < 0 || entrypoint.UnlockDurationMS > MaxUnlockDurationMS {
			return fmt.Errorf("entrypoint %q: unlock duration must be 0 (default) or 1-%d milliseconds", entrypoint.ID, MaxUnlockDurationMS)
		}

		seen[entrypoint.ID] = struct{}{}
	}

	if cfg.HomeKit.PIN != "" && !validHomeKitPIN(cfg.HomeKit.PIN) {
		return ErrInvalidHomeKitPIN
	}

	if channel := cfg.System.UpdateChannel; channel != "" && channel != UpdateChannelStable && channel != UpdateChannelBeta {
		return fmt.Errorf("invalid update channel %q", channel)
	}

	if wait := cfg.System.RingAttribution.MaxWaitMS; wait != 0 && (wait < MinRingAttributionMaxWaitMS || wait > MaxRingAttributionMaxWaitMS) {
		return fmt.Errorf("ring attribution wait must be 0 (default) or %d-%d milliseconds", MinRingAttributionMaxWaitMS, MaxRingAttributionMaxWaitMS)
	}

	if powerSave := cfg.System.WiFi.PowerSave; powerSave != WiFiPowerSaveUnset && powerSave != WiFiPowerSaveOn && powerSave != WiFiPowerSaveOff {
		return fmt.Errorf("invalid wifi power save %q", powerSave)
	}

	return nil
}

func validateMetadata(metadata Metadata) error {
	if strings.TrimSpace(metadata.Model) == "" || strings.TrimSpace(metadata.MAC) == "" {
		return ErrMissingMetadata
	}

	return nil
}

func saveNew(path string, cfg Config) error {
	return save(path, cfg, true)
}

func save(path string, cfg Config, exclusive bool) error {
	data, err := encode(cfg)
	if err != nil {
		return err
	}

	if err := storage.WritePrivateFile(path, ".config-*.yaml", data, exclusive); err != nil {
		if exclusive && errors.Is(err, os.ErrExist) {
			return ErrConfigExists
		}

		return fmt.Errorf("save config: %w", err)
	}

	return nil
}

// encode renders the on-disk document. Every persistedConfig field is read back
// by Load, and Load rejects unknown fields, so this is a lossless round trip for
// any config.yaml the companion can open.
func encode(cfg Config) ([]byte, error) {
	data, err := yaml.Marshal(persistedConfig{
		Companion: persistedCompanion{
			Entrypoints: cfg.Companion.Entrypoints,
			SIP:         cfg.Companion.SIP,
		},
		Logging: cfg.Logging,
		Auth:    persistedAuth{HomeAssistant: cfg.Auth, WebUI: cfg.WebUI},
		System: persistedSystem{Reboot: struct {
			Enabled bool `yaml:"enabled"`
		}{Enabled: cfg.System.RebootEnabled}, Updates: persistedUpdates{Enabled: cfg.System.UpdateEnabled, Exposed: cfg.System.UpdateExposed, Channel: persistedChannel(cfg.System.UpdateChannel)}, Services: cfg.System.Services, RingAttribution: cfg.System.RingAttribution, WiFi: cfg.System.WiFi},
		HomeKit: cfg.HomeKit,
	})
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}

	return data, nil
}

func persistedChannel(channel string) string {
	if channel == UpdateChannelStable {
		return ""
	}

	return channel
}

func ensureSingleDocument(decoder *yaml.Decoder) error {
	var extra any

	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("decode config document: %w", err)
	}

	return errors.New("config must contain one document")
}

func RandomHex(size int) (string, error) {
	bytes := make([]byte, size)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	return hex.EncodeToString(bytes), nil
}

func GenerateClaimCode() (string, error) {
	first, err := RandomHex(2)
	if err != nil {
		return "", err
	}

	second, err := RandomHex(2)
	if err != nil {
		return "", err
	}

	return first + "-" + second, nil
}

func ValidClaimCode(code string) bool {
	if len(code) != 9 || code[4] != '-' {
		return false
	}

	_, err := hex.DecodeString(code[:4] + code[5:])

	return err == nil
}

func validBearerTokenHash(value string) bool {
	if len(value) != 64 {
		return false
	}

	_, err := hex.DecodeString(value)

	return err == nil
}

func validPairingState(state PairingState) bool {
	switch state {
	case PairingStateSetupRequired, PairingStateClaimable, PairingStateClaimed, PairingStateError:
		return true
	default:
		return false
	}
}

func validInstanceID(value string) bool {
	if len(value) != 32 {
		return false
	}

	_, err := hex.DecodeString(value)

	return err == nil
}

func GenerateHomeKitPIN() (string, error) {
	for range 10 {
		value, err := rand.Int(rand.Reader, big.NewInt(100000000))
		if err != nil {
			return "", err
		}

		pin := fmt.Sprintf("%03d-%02d-%03d", value.Int64()/100000, value.Int64()/1000%100, value.Int64()%1000)
		if pin != "111-11-111" && pin != "123-45-678" {
			return pin, nil
		}
	}

	return "", errors.New("failed to generate homekit pin after 10 attempts")
}

func GenerateHomeKitSetupID() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	setupID := make([]byte, 4)
	for i := range setupID {
		value, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}

		setupID[i] = alphabet[value.Int64()]
	}

	return string(setupID), nil
}

func validHomeKitPIN(pin string) bool {
	if len(pin) != 10 || pin[3] != '-' || pin[6] != '-' {
		return false
	}

	for i := range pin {
		if i == 3 || i == 6 {
			continue
		}

		if pin[i] < '0' || pin[i] > '9' {
			return false
		}
	}

	return true
}

func clone(cfg Config) Config {
	cfgCopy := cfg
	cfgCopy.Companion.Entrypoints = append([]Entrypoint{}, cfg.Companion.Entrypoints...)

	cfgCopy.System.Services = make(map[string]Service, len(cfg.System.Services))
	maps.Copy(cfgCopy.System.Services, cfg.System.Services)

	return cfgCopy
}
