package notify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// APNs environments a device token belongs to.
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

// Device is one iOS app install registered for APNs pushes. Token is the
// hex APNs device token: a delivery credential, never logged or returned to
// clients. Server is the app's own name for this daemon, added to pushed
// ycc:// links so a tap opens the right connection.
type Device struct {
	ID           string    `json:"id"`
	Token        string    `json:"token"`
	Environment  string    `json:"environment"`
	Name         string    `json:"name,omitempty"`
	Server       string    `json:"server,omitempty"`
	RegisteredAt time.Time `json:"registered_at"`
}

// Devices is the daemon's push-device registry. A non-empty path persists it
// owner-only; an empty path keeps it in memory.
type Devices struct {
	mu      sync.Mutex
	path    string
	devices []Device
}

// ErrInvalidDevice marks a registration rejected for its content.
var ErrInvalidDevice = errors.New("invalid push device")

type devicesDoc struct {
	Devices []Device `json:"devices"`
}

// OpenDevices loads the registry at path (a missing file means none).
func OpenDevices(path string) (*Devices, error) {
	d := &Devices{path: path}
	if path == "" {
		return d, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read push devices: %w", err)
	}
	var doc devicesDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse push devices %s: %w", path, err)
	}
	d.devices = doc.Devices
	return d, nil
}

// ValidToken reports whether s looks like a hex APNs device token.
func ValidToken(s string) bool {
	if len(s) < 32 || len(s) > 512 || len(s)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Register adds or replaces a device. A device keeps its id across token
// changes; a token already held by another id moves to this one. An empty id
// is derived from the token.
func (d *Devices) Register(dev Device, now time.Time) (Device, error) {
	dev.Token = strings.ToLower(strings.TrimSpace(dev.Token))
	if !ValidToken(dev.Token) {
		return Device{}, fmt.Errorf("%w: token must be a hex APNs device token", ErrInvalidDevice)
	}
	switch dev.Environment {
	case EnvProduction, EnvDevelopment:
	default:
		return Device{}, fmt.Errorf("%w: environment must be %q or %q", ErrInvalidDevice, EnvProduction, EnvDevelopment)
	}
	dev.ID = strings.TrimSpace(dev.ID)
	if dev.ID == "" {
		sum := sha256.Sum256([]byte(dev.Token))
		dev.ID = "apns-" + hex.EncodeToString(sum[:6])
	}
	if len(dev.ID) > 128 || len(dev.Name) > 256 || len(dev.Server) > 256 {
		return Device{}, fmt.Errorf("%w: id, name or server too long", ErrInvalidDevice)
	}
	dev.RegisteredAt = now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	next := make([]Device, 0, len(d.devices)+1)
	for _, old := range d.devices {
		if old.ID != dev.ID && old.Token != dev.Token {
			next = append(next, old)
		}
	}
	next = append(next, dev)
	if err := d.save(next); err != nil {
		return Device{}, err
	}
	d.devices = next
	return dev, nil
}

// List returns a copy of the registered devices, oldest registration first.
func (d *Devices) List() []Device {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Device(nil), d.devices...)
}

// Remove drops the device with the given id, reporting whether it existed.
func (d *Devices) Remove(id string) (bool, error) {
	return d.drop(func(dev Device) bool { return dev.ID == id })
}

// RemoveDead drops sent, the registration a push went to, after APNs
// reported its token dead. A registration renewed since (a newer
// RegisteredAt, or one after invalidatedAt when APNs gave that time) is kept:
// the late answer is about the old token state.
func (d *Devices) RemoveDead(sent Device, invalidatedAt time.Time) (bool, error) {
	if !invalidatedAt.IsZero() && sent.RegisteredAt.After(invalidatedAt) {
		return false, nil
	}
	return d.drop(func(dev Device) bool {
		return dev.ID == sent.ID && dev.Token == sent.Token && dev.RegisteredAt.Equal(sent.RegisteredAt)
	})
}

func (d *Devices) drop(match func(Device) bool) (bool, error) {
	if d == nil {
		return false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	next := make([]Device, 0, len(d.devices))
	for _, dev := range d.devices {
		if !match(dev) {
			next = append(next, dev)
		}
	}
	if len(next) == len(d.devices) {
		return false, nil
	}
	if err := d.save(next); err != nil {
		return false, err
	}
	d.devices = next
	return true, nil
}

// save writes the registry atomically and owner-only: it holds device tokens.
func (d *Devices) save(all []Device) error {
	if d.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(devicesDoc{Devices: all}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(d.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("write push devices: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".push-devices-*.json")
	if err != nil {
		return fmt.Errorf("write push devices: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("write push devices: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write push devices: %w", err)
	}
	if err := os.Rename(tmp.Name(), d.path); err != nil {
		return fmt.Errorf("write push devices: %w", err)
	}
	return nil
}
