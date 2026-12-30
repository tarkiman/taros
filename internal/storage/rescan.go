package storage

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RescanReport says what a rescan did and found.
type RescanReport struct {
	Hosts   int  `json:"hosts"`   // USB storage controllers asked to look again
	Udev    bool `json:"udev"`    // device rules were re-run
	Found   int  `json:"found"`   // drives that were not listed before
	Mounted int  `json:"mounted"` // partitions that were not mounted before and are now
	Drives  int  `json:"drives"`  // external drives listed afterwards
}

// Rescan asks the kernel to look for disks again and then mounts what it finds. Safe by
// construction: it only reads the bus, re-runs udev's rules and mounts the same way the
// background loop would. It cannot bring back a device the USB bus never enumerated.
func (m *Manager) Rescan(ctx context.Context) (RescanReport, error) {
	var rep RescanReport
	if err := m.guard(); err != nil {
		return rep, err
	}
	before := m.snapshotState(ctx)

	// 1. USB mass-storage controllers rescan their LUNs: a dock whose second bay
	// woke up late is a new LUN, not a new USB device.
	hosts, _ := os.ReadDir(filepath.Join(m.Paths.SysClass, "scsi_host"))
	for _, h := range hosts {
		dir := filepath.Join(m.Paths.SysClass, "scsi_host", h.Name())
		name, err := os.ReadFile(filepath.Join(dir, "proc_name"))
		if err != nil || strings.TrimSpace(string(name)) != "usb-storage" {
			continue
		}
		// Open without creating: the file is a sysfs attribute, and a missing one must
		// stay missing rather than become a stray file.
		f, err := os.OpenFile(filepath.Join(dir, "scan"), os.O_WRONLY, 0)
		if err == nil {
			_, err = f.WriteString("- - -\n")
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			slog.Warn("storage: pindai ulang host SCSI gagal", "host", h.Name(), "err", err)
			continue
		}
		rep.Hosts++
	}

	// 2. udev re-reads every block device, so UUID/label links exist for what the
	// kernel saw but udev had not finished (or had given up on).
	if _, err := m.LookPath("udevadm"); err == nil {
		if _, err := m.Run.Run(ctx, m.tool("udevadm"), "trigger", "--subsystem-match=block"); err == nil {
			_, _ = m.Run.Run(ctx, m.tool("udevadm"), "settle", "--timeout=10")
			rep.Udev = true
		}
	}

	// 3. Pressing the button is a request: forget earlier give-ups and "unmounted on
	// purpose" marks of fstab drives, then let the normal loop do the work, twice
	// (the first look only notes new drives, the second one mounts them).
	m.stateMu.Lock()
	m.heal = map[string]*healState{}
	for path := range m.unmountedByUser {
		for _, c := range m.healCands {
			if c.Path == path {
				delete(m.unmountedByUser, path)
			}
		}
	}
	m.pending = true
	// New drives are "young" for the heal grace period; a rescan is explicit, so
	// age them instead of making the user wait.
	for path, t := range m.firstSeen {
		if m.Now().Sub(t) < healGrace {
			m.firstSeen[path] = m.Now().Add(-healGrace)
		}
	}
	m.stateMu.Unlock()
	m.invalidate()
	m.tick(ctx)
	select {
	case <-ctx.Done():
	case <-time.After(1200 * time.Millisecond):
	}
	m.stateMu.Lock()
	m.pending = true
	m.stateMu.Unlock()
	m.tick(ctx)

	after := m.snapshotState(ctx)
	rep.Drives = len(after.paths)
	for p := range after.paths {
		if !before.paths[p] {
			rep.Found++
		}
	}
	for p := range after.mounted {
		if !before.mounted[p] {
			rep.Mounted++
		}
	}
	slog.Info("storage: pindai ulang", "hosts", rep.Hosts, "udev", rep.Udev, "baru", rep.Found, "ter-mount", rep.Mounted)
	return rep, nil
}

type stateSet struct{ paths, mounted map[string]bool }

func (m *Manager) snapshotState(ctx context.Context) stateSet {
	m.invalidate()
	s := stateSet{paths: map[string]bool{}, mounted: map[string]bool{}}
	for _, d := range m.Status(ctx).Disks {
		for _, p := range d.Partitions {
			s.paths[p.Path] = true
			if p.State == StateMounted || p.State == StateMountedRO {
				s.mounted[p.Path] = true
			}
		}
	}
	return s
}
