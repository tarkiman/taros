package storage

import (
	"strings"
)

// A container that bind-mounts a drive's folder only sees the drive if the drive was
// already mounted when the container started: the bind mount is private, so a drive
// mounted afterwards is invisible inside, which then shows the empty folder underneath.
// Docker does not notice. This finds such mounts by comparing devices: the host's mount
// that holds the source against what the container has at the destination.

// Bind is one bind mount of a container.
type Bind struct{ Source, Destination string }

// StaleBind is a bind whose container still sees the folder beneath a drive.
type StaleBind struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	MountPoint  string `json:"mountPoint"` // the host mount that holds Source
}

type mountLine struct{ dev, point string }

func parseMountinfo(data string) []mountLine {
	var out []mountLine
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		out = append(out, mountLine{dev: f[2], point: unescapeMount(f[4])})
	}
	return out
}

// StaleBinds returns the binds of one container whose view lacks the host's mount.
// hostInfo and containerInfo are /proc/self/mountinfo and /proc/<pid>/mountinfo.
// Binds whose source lives on the root filesystem are never reported: nothing was
// supposed to be mounted there. A bind of a parent folder that only has drives mounted
// inside it is not detected.
func StaleBinds(hostInfo, containerInfo string, binds []Bind) []StaleBind {
	host := parseMountinfo(hostInfo)
	cont := parseMountinfo(containerInfo)
	var out []StaleBind
	for _, b := range binds {
		src := strings.TrimRight(b.Source, "/")
		var best *mountLine
		for i, h := range host {
			if h.point == "/" || !(src == h.point || strings.HasPrefix(src, h.point+"/")) {
				continue
			}
			if best == nil || len(h.point) >= len(best.point) { // later lines win at equal length
				best = &host[i]
			}
		}
		if best == nil {
			continue
		}
		var seen *mountLine
		for i, c := range cont {
			if c.point == strings.TrimRight(b.Destination, "/") {
				seen = &cont[i] // the last one is what the container sees
			}
		}
		if seen == nil || seen.dev == best.dev {
			continue
		}
		out = append(out, StaleBind{Source: b.Source, Destination: b.Destination, MountPoint: best.point})
	}
	return out
}
