package session

import (
	"path/filepath"

	"github.com/whyrusleeping/ycc/internal/notify"
)

// SetPushDevices installs the APNs device registry the push-device RPCs
// manage. The notifier reads the same registry.
func (m *Manager) SetPushDevices(d *notify.Devices) { m.pushDevices = d }

// PushDevices returns the APNs device registry, or nil when none is installed.
func (m *Manager) PushDevices() *notify.Devices { return m.pushDevices }

// APNsEnabled reports whether the notifier delivers native iOS pushes.
func (m *Manager) APNsEnabled() bool { return m.notifier.APNsEnabled() }

// ProjectName resolves a project name the way session RPCs do (an empty name
// is the sole project) and returns its registered label.
func (m *Manager) ProjectName(name string) (string, error) {
	ws, err := m.resolveProjectWorkspace(name)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(ws)
	if err != nil {
		return "", err
	}
	return m.projectLabel(abs), nil
}
