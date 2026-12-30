package storage

import (
	"context"
	"log/slog"
	"time"
)

// Drives that /etc/fstab manages are mounted by systemd once, at boot (with nofail, so a
// missing drive does not stop the boot). A drive that shows up later, which happens after
// a power cut when the dock or disk is slow to start, stays unmounted for good. Healing
// runs the one thing fstab already promises, `mount <target>`, once the device is there.
// It never mounts anything fstab does not list, and never undoes an unmount that somebody
// did on purpose.

// healBackoff is the wait before each further attempt; after the last one TarOS gives up
// until the drive is plugged in again or someone presses Mount or rescans.
var healBackoff = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// healGrace is how long a drive is left alone after first being seen: at boot systemd
// may be mounting it at that very moment.
const healGrace = 20 * time.Second

type healState struct {
	attempts int
	next     time.Time
	gaveUp   bool
}

// setHealCandidates remembers the fstab drives that are present but not mounted. Called
// whenever the device list or the mount table changed.
func (m *Manager) setHealCandidates(current map[string]Partition) {
	var c []Partition
	for _, p := range current {
		if p.State == StateFstab && p.FstabMountPoint != "" {
			c = append(c, p)
		}
	}
	m.stateMu.Lock()
	m.healCands = c
	m.stateMu.Unlock()
}

// healDue is the cheap path for a tick that saw no change: only does anything when a
// candidate is waiting for its next attempt.
func (m *Manager) healDue(ctx context.Context) {
	m.stateMu.Lock()
	n := len(m.healCands)
	m.stateMu.Unlock()
	if n == 0 {
		return
	}
	if ok, _ := m.canMount(); !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.healLocked(ctx) {
		m.stateMu.Lock()
		m.lastFP = m.fingerprint()
		m.stateMu.Unlock()
	}
}

// healLocked tries every candidate that is due; it reports whether it mounted anything.
// The caller holds m.mu.
func (m *Manager) healLocked(ctx context.Context) bool {
	if m.Store.Get().NoFstabHeal {
		return false
	}
	now := m.Now()
	m.stateMu.Lock()
	cands := append([]Partition(nil), m.healCands...)
	m.stateMu.Unlock()

	acted := false
	for _, p := range cands {
		m.stateMu.Lock()
		st := m.heal[p.Path]
		byUser := m.unmountedByUser[p.Path]
		young := now.Sub(m.firstSeen[p.Path]) < healGrace
		m.stateMu.Unlock()
		switch {
		case byUser || young:
			continue
		case st != nil && (st.gaveUp || now.Before(st.next)):
			continue
		}
		if m.targetMounted(p.FstabMountPoint) {
			m.dropCandidate(p.Path)
			continue
		}
		acted = true
		err := m.mountFstabLocked(ctx, p)
		m.stateMu.Lock()
		if err == nil {
			delete(m.heal, p.Path)
			m.stateMu.Unlock()
			m.dropCandidate(p.Path)
			slog.Info("storage: drive fstab di-mount ulang otomatis", "device", p.Path, "label", p.Label, "target", p.FstabMountPoint)
			continue
		}
		if st == nil {
			st = &healState{}
			m.heal[p.Path] = st
		}
		st.attempts++
		if st.attempts > len(healBackoff) {
			st.gaveUp = true
			slog.Warn("storage: menyerah me-mount ulang drive fstab", "device", p.Path, "attempts", st.attempts, "err", err)
		} else {
			st.next = now.Add(healBackoff[st.attempts-1])
			slog.Warn("storage: mount ulang drive fstab gagal", "device", p.Path, "attempt", st.attempts, "err", err)
		}
		m.stateMu.Unlock()
	}
	return acted
}

func (m *Manager) dropCandidate(path string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	for i, c := range m.healCands {
		if c.Path == path {
			m.healCands = append(m.healCands[:i], m.healCands[i+1:]...)
			return
		}
	}
}

func (m *Manager) targetMounted(target string) bool {
	for _, r := range m.readMounts() {
		if r.point == target {
			return true
		}
	}
	return false
}

// SetFstabHeal turns the automatic re-mount of fstab drives on or off. It only repeats
// what fstab already says, so it widens nothing and asks for no password.
func (m *Manager) SetFstabHeal(on bool) error {
	return m.Store.Update(func(s *Settings) { s.NoFstabHeal = !on })
}
