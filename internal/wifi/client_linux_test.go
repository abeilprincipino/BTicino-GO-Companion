package wifi

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeSysClassNet(t *testing.T, wireless []string, wired []string) {
	t.Helper()

	root := t.TempDir()
	for _, name := range wired {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range wireless {
		if err := os.MkdirAll(filepath.Join(root, name, "phy80211"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	old := sysClassNet
	sysClassNet = root

	t.Cleanup(func() { sysClassNet = old })
}

func TestInterfacePicksTheWirelessOne(t *testing.T) {
	fakeSysClassNet(t, []string{"wlan0"}, []string{"eth0", "lo", "usb0"})

	iface, err := Interface()
	if err != nil || iface != "wlan0" {
		t.Fatalf("Interface() = %q, %v; want wlan0", iface, err)
	}
}

func TestInterfaceNoneWhenWired(t *testing.T) {
	fakeSysClassNet(t, nil, []string{"eth0", "lo"})

	iface, err := Interface()
	if err != nil || iface != "" {
		t.Fatalf("Interface() = %q, %v; want none", iface, err)
	}
}

func TestInterfaceIsStableWithSeveral(t *testing.T) {
	fakeSysClassNet(t, []string{"wlan1", "wlan0"}, nil)

	iface, _ := Interface()
	if iface != "wlan0" {
		t.Fatalf("Interface() = %q, want wlan0", iface)
	}
}
