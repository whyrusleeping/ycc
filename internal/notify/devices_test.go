package notify

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDevicesRegisterReplaceAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "push-devices.json")
	d, err := OpenDevices(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := d.Register(Device{ID: "phone", Token: tokenOf(1), Environment: EnvProduction, Name: "iPhone"}, now); err != nil {
		t.Fatal(err)
	}
	// Same install, new token: replaced, not duplicated.
	if _, err := d.Register(Device{ID: "phone", Token: tokenOf(2), Environment: EnvProduction}, now); err != nil {
		t.Fatal(err)
	}
	// Another install reporting the same token takes it over.
	if _, err := d.Register(Device{ID: "reinstall", Token: tokenOf(2), Environment: EnvProduction}, now); err != nil {
		t.Fatal(err)
	}
	// An id-less registration derives a stable id from the token.
	dev, err := d.Register(Device{Token: tokenOf(3), Environment: EnvDevelopment}, now)
	if err != nil || dev.ID == "" {
		t.Fatalf("derived id = %q, err %v", dev.ID, err)
	}
	if got := d.List(); len(got) != 2 || got[0].ID != "reinstall" || got[1].ID != dev.ID {
		t.Fatalf("devices = %+v", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("device file mode %o, want 600", mode)
	}

	reloaded, err := OpenDevices(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.List(); len(got) != 2 || got[0].Token != tokenOf(2) {
		t.Fatalf("reloaded devices = %+v", got)
	}
	if removed, err := reloaded.Remove("reinstall"); err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if removed, _ := reloaded.Remove("reinstall"); removed {
		t.Fatal("second remove reported a device")
	}
	again, _ := OpenDevices(path)
	if len(again.List()) != 1 {
		t.Fatalf("removal not persisted: %+v", again.List())
	}
}

func TestDevicesRejectInvalidRegistrations(t *testing.T) {
	d, _ := OpenDevices("")
	for _, dev := range []Device{
		{ID: "x", Token: "nothex", Environment: EnvProduction},
		{ID: "x", Token: "abcd", Environment: EnvProduction},
		{ID: "x", Token: tokenOf(1), Environment: "staging"},
	} {
		if _, err := d.Register(dev, time.Now()); !errors.Is(err, ErrInvalidDevice) {
			t.Errorf("Register(%+v) err = %v, want ErrInvalidDevice", dev, err)
		}
	}
	if len(d.List()) != 0 {
		t.Fatal("invalid registration stored")
	}
}
