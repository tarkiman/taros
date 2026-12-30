package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fstabDrive plugs hdd() with an fstab line whose target exists; returns the target.
func fstabDrive(w *world) string {
	w.plug(hdd())
	mp := filepath.Join(w.dir, "mnt", "backup")
	os.MkdirAll(mp, 0o755)
	w.fstab("UUID=1111-2222 " + mp + " exfat defaults,nofail 0 0\n")
	return mp
}

// The reason for healing: systemd gave up at boot, the drive showed up later.
func TestAnFstabDriveThatAppearsLateIsMountedByItself(t *testing.T) {
	w := newWorld(t)
	mp := fstabDrive(w)
	w.ticks(1)
	if len(w.called("mount")) != 0 {
		t.Fatalf("a drive is left alone while it is new (systemd may be mounting it): %v", w.calls)
	}
	w.ticks(10)
	if got := w.called("mount " + mp); len(got) != 1 {
		t.Fatalf("exactly one `mount <target>`: %v", w.calls)
	}
	if p := w.part("/dev/sdc1"); p.State != StateMounted || p.ManagedBy != "fstab" || p.MountPoint != mp {
		t.Errorf("%+v", p)
	}
	n := len(w.calls)
	w.ticks(10)
	if len(w.calls) != n && len(w.called("mount")) != 1 {
		t.Errorf("a mounted drive is not mounted again: %v", w.calls)
	}
}

func TestHealingRetriesWithBackoffThenGivesUp(t *testing.T) {
	w := newWorld(t)
	fstabDrive(w)
	w.failRW["/dev/sdc1"] = "mount: wrong fs type"
	w.ticks(400)
	attempts := len(w.called("mount"))
	if attempts < 2 || attempts > len(healBackoff)+1 {
		t.Fatalf("expected a few spaced retries and then none, got %d", attempts)
	}
	if p := w.part("/dev/sdc1"); p.State != StateFstab || p.Error == "" {
		t.Errorf("stays visible with the reason: %+v", p)
	}
	// Whoever fixes the cause and presses Mount is not blocked by an earlier give-up.
	delete(w.failRW, "/dev/sdc1")
	if err := w.m.Mount(context.Background(), "/dev/sdc1"); err != nil {
		t.Fatal(err)
	}
}

func TestHealingNeverUndoesAnUnmountSomebodyDidOnPurpose(t *testing.T) {
	w := newWorld(t)
	mp := fstabDrive(w)
	w.ticks(10) // healed
	if len(w.called("mount "+mp)) != 1 {
		t.Fatalf("setup: %v", w.calls)
	}
	// someone unmounts it in a terminal (e.g. to run fsck)
	w.mu.Lock()
	delete(w.mounts, "/dev/sdc1")
	w.mu.Unlock()
	w.sync()
	w.ticks(30)
	if got := len(w.called("mount " + mp)); got != 1 {
		t.Errorf("mounted again behind their back: %d mounts", got)
	}
	// but unplug and replug is a new start
	w.unplug("sdc", false)
	w.ticks(1)
	w.plug(hdd())
	w.ticks(10)
	if got := len(w.called("mount " + mp)); got != 2 {
		t.Errorf("a replugged drive is healed again: %d mounts", got)
	}
}

func TestHealingCanBeTurnedOffAndOnlyTouchesFstabDrives(t *testing.T) {
	w := newWorld(t)
	fstabDrive(w)
	w.m.SetFstabHeal(false)
	w.ticks(20)
	if len(w.called("mount")) != 0 {
		t.Fatalf("off means off: %v", w.calls)
	}
	if w.m.Store.Get().NoFstabHeal != true {
		t.Error("setting not stored")
	}
	w.m.SetFstabHeal(true)
	w.ticks(5)
	if len(w.called("mount")) != 1 {
		t.Errorf("on again: %v", w.calls)
	}

	// A drive fstab does not list is the auto-mount setting's business, never healing's.
	w2 := newWorld(t)
	w2.m.Store.Update(func(s *Settings) { s.AutoMount = false })
	w2.plug(flash())
	w2.ticks(20)
	if len(w2.called("mount")) != 0 {
		t.Errorf("healing must not mount drives fstab does not list: %v", w2.calls)
	}
}

func TestRescanFindsDrivesAndMountsThem(t *testing.T) {
	w := newWorld(t)
	w.tools["udevadm"] = true
	mp := fstabDrive(w)
	w.ticks(1) // seen, but still too new to heal
	host := filepath.Join(w.dir, "sys/class/scsi_host")
	for name, proc := range map[string]string{"host0": "usb-storage", "host1": "ahci"} {
		os.MkdirAll(filepath.Join(host, name), 0o755)
		os.WriteFile(filepath.Join(host, name, "proc_name"), []byte(proc+"\n"), 0o644)
	}
	os.WriteFile(filepath.Join(host, "host0", "scan"), nil, 0o644) // sysfs creates these itself
	rep, err := w.m.Rescan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Hosts != 1 || !rep.Udev || rep.Mounted != 1 || rep.Drives != 1 {
		t.Errorf("%+v", rep)
	}
	if b, _ := os.ReadFile(filepath.Join(host, "host0", "scan")); !strings.HasPrefix(string(b), "- - -") {
		t.Errorf("usb-storage host was not asked to rescan: %q", b)
	}
	if _, err := os.Stat(filepath.Join(host, "host1", "scan")); err == nil {
		t.Error("only usb-storage hosts are rescanned, never the system's own SATA/NVMe")
	}
	if got := w.called("udevadm trigger --subsystem-match=block"); len(got) != 1 {
		t.Errorf("udev trigger: %v", w.calls)
	}
	if got := w.called("mount " + mp); len(got) != 1 {
		t.Errorf("the drive is mounted: %v", w.calls)
	}
}

func TestRescanForgivesAnEarlierGiveUpAndRefusesWithoutRoot(t *testing.T) {
	w := newWorld(t)
	fstabDrive(w)
	w.failRW["/dev/sdc1"] = "mount: busy"
	w.ticks(400)
	before := len(w.called("mount"))
	delete(w.failRW, "/dev/sdc1")
	rep, err := w.m.Rescan(context.Background())
	if err != nil || rep.Mounted != 1 || len(w.called("mount")) != before+1 {
		t.Errorf("%+v %v", rep, err)
	}

	w2 := newWorld(t)
	w2.m.IsRoot = func() bool { return false }
	if _, err := w2.m.Rescan(context.Background()); err == nil {
		t.Error("without root a rescan must refuse")
	}
}

func TestStaleBinds(t *testing.T) {
	host := strings.Join([]string{
		"22 1 259:2 / / rw - ext4 /dev/nvme0n1p2 rw",
		"40 22 0:50 / /DATA/MOUNT/HDD_4TB rw - fuseblk /dev/sdb2 rw",
		"41 22 8:1 / /DATA/MOUNT/My\\040Disk rw - exfat /dev/sda1 rw",
		"42 22 0:60 / /DATA/MOUNT/SMB_SSD rw - cifs //nas/MEDIA rw",
	}, "\n")
	// The container started before the drives were mounted: all it has is the root fs.
	stale := strings.Join([]string{
		"100 90 259:2 /DATA/MOUNT/HDD_4TB /media rw - ext4 /dev/nvme0n1p2 rw",
		"101 90 259:2 /DATA/MOUNT/My\\040Disk /disk rw - ext4 /dev/nvme0n1p2 rw",
		"102 90 0:60 / /smb rw - cifs //nas/MEDIA rw",
		"103 90 259:2 /srv/app /app rw - ext4 /dev/nvme0n1p2 rw",
	}, "\n")
	binds := []Bind{
		{"/DATA/MOUNT/HDD_4TB", "/media"},
		{"/DATA/MOUNT/HDD_4TB/Movies", "/movies"}, // not mounted in the container at all
		{"/DATA/MOUNT/My Disk", "/disk"},
		{"/DATA/MOUNT/SMB_SSD", "/smb"},
		{"/srv/app", "/app"}, // root filesystem: never a drive
	}
	got := StaleBinds(host, stale, binds)
	if len(got) != 2 || got[0].Destination != "/media" || got[0].MountPoint != "/DATA/MOUNT/HDD_4TB" || got[1].Destination != "/disk" {
		t.Fatalf("%+v", got)
	}
	// After a restart the container has the drives' own devices.
	fresh := strings.Join([]string{
		"100 90 0:50 / /media rw - fuseblk /dev/sdb2 rw",
		"101 90 8:1 / /disk rw - exfat /dev/sda1 rw",
	}, "\n")
	if got := StaleBinds(host, fresh, binds); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}
