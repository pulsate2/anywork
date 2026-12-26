package sysmon

import (
	"context"
	"errors"
	"sort"
)

var (
	ErrBadPort         = errors.New("端口号必须是 1–65535 的整数")
	ErrPortUnsupported = errors.New("当前平台不支持按端口查找应用（仅 Linux / Windows 可用）")
)

type PortBinding struct {
	Protocol      string `json:"protocol"`
	LocalAddress  string `json:"localAddress"`
	RemoteAddress string `json:"remoteAddress"`
	State         string `json:"state"`
	PID           int    `json:"pid"`
	Name          string `json:"name"`
	Cmd           string `json:"cmd"`
	User          string `json:"user"`
}

type PortLookup struct {
	Source   string        `json:"source"`
	Limited  bool          `json:"limited,omitempty"`
	Port     int           `json:"port"`
	Bindings []PortBinding `json:"bindings"`
	Warning  string        `json:"warning,omitempty"`
}

// LookupPort 查询服务所在网络命名空间的本地端口,独立于概览的 CPU 采样与前 N 条进程。
// 查询只读,只读模式下也可使用。
func (m *Monitor) LookupPort(ctx context.Context, port int) (PortLookup, error) {
	if port < 1 || port > 65535 {
		return PortLookup{}, ErrBadPort
	}
	result, err := lookupPort(ctx, port)
	if err != nil {
		return PortLookup{}, err
	}
	result.Port = port
	if result.Bindings == nil {
		result.Bindings = []PortBinding{}
	}
	sort.Slice(result.Bindings, func(i, j int) bool {
		a, b := result.Bindings[i], result.Bindings[j]
		if a.Protocol != b.Protocol {
			return a.Protocol < b.Protocol
		}
		if a.LocalAddress != b.LocalAddress {
			return a.LocalAddress < b.LocalAddress
		}
		if a.PID != b.PID {
			return a.PID < b.PID
		}
		return a.RemoteAddress < b.RemoteAddress
	})
	for _, b := range result.Bindings {
		if b.Name == "" && result.Source != "probe" {
			if result.Warning != "" {
				result.Warning += "；"
			}
			result.Warning += "部分连接无法读取应用信息，进程可能已退出、连接处于 TIME_WAIT 或服务权限不足"
			break
		}
	}
	return result, nil
}

// SnapshotForPort 在裁剪 CPU/内存排行榜之前筛选 PID,低占用进程也能被查到。
func (m *Monitor) SnapshotForPort(ctx context.Context, port, procLimit int, sortBy string) (Snapshot, error) {
	lookup, err := m.LookupPort(ctx, port)
	if err != nil {
		return Snapshot{}, err
	}
	return m.snapshotWithPort(lookup, procLimit, sortBy), nil
}

func (m *Monitor) snapshotWithPort(lookup PortLookup, procLimit int, sortBy string) Snapshot {
	var pids map[int]bool
	filtered := lookup.Source != "probe"
	if len(lookup.Bindings) > 0 {
		known := false
		for _, binding := range lookup.Bindings {
			if binding.PID > 0 {
				known = true
				break
			}
		}
		filtered = filtered && known
	}
	if filtered {
		pids = make(map[int]bool)
		for _, binding := range lookup.Bindings {
			if binding.PID > 0 {
				pids[binding.PID] = true
			}
		}
		procLimit = maxProcs
	}
	snap := m.snapshot(procLimit, sortBy, pids)
	snap.Port, snap.PortFiltered = &lookup, filtered
	if filtered {
		seen := make(map[int]bool)
		for _, p := range snap.Processes {
			seen[p.PID] = true
		}
		for _, b := range lookup.Bindings {
			if b.PID > 0 && !seen[b.PID] && len(snap.Processes) < maxProcs {
				snap.Processes = append(snap.Processes, Process{PID: b.PID, Name: b.Name, Cmd: b.Cmd, User: b.User, Partial: true})
				seen[b.PID] = true
			}
		}
	}
	return snap
}
