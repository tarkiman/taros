package docker

import (
	"context"
	"strings"
)

// ContainerBinds is a running container with its host bind mounts.
type ContainerBinds struct {
	ID    string
	Name  string
	Pid   int
	Binds [][2]string // source, destination
}

// RunningBinds lists the running containers that bind-mount host paths. A container that
// disappears between the list and its inspect is skipped.
func (c *Client) RunningBinds(ctx context.Context) ([]ContainerBinds, error) {
	var list []rawContainer
	if err := c.getJSON(ctx, "/containers/json", &list); err != nil {
		return nil, err
	}
	var out []ContainerBinds
	for _, r := range list {
		var raw struct {
			Name   string
			State  struct{ Pid int }
			Mounts []struct {
				Type, Source, Destination string
			}
		}
		if err := c.getJSON(ctx, "/containers/"+r.ID+"/json", &raw); err != nil || raw.State.Pid <= 0 {
			continue
		}
		cb := ContainerBinds{ID: r.ID, Name: strings.TrimPrefix(raw.Name, "/"), Pid: raw.State.Pid}
		for _, m := range raw.Mounts {
			if m.Type == "bind" && m.Source != "" {
				cb.Binds = append(cb.Binds, [2]string{m.Source, m.Destination})
			}
		}
		if len(cb.Binds) > 0 {
			out = append(out, cb)
		}
	}
	return out, nil
}
