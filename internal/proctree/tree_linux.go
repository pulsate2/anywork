//go:build linux

// Package proctree captures subprocess ownership before sending exit signals.
package proctree

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

type process struct {
	pid, parent, group, session int
	start                       uint64
}

// Tree retains process identities even after their parent exits and they are
// reparented. Android uses this implementation too.
type Tree struct {
	root     int
	members  map[int]process
	fallback bool
}

// Capture includes descendants that created their own process group/session,
// plus jobs in the root's process group or (for PTYs) its private session.
func Capture(pid int) *Tree {
	t := &Tree{root: pid, members: make(map[int]process)}
	p, ok := readProcess(pid)
	if !ok {
		t.fallback = true
		return t
	}
	t.members[pid] = p
	t.refresh()
	return t
}

// Signal refreshes the tree before signalling children, then the root. Keeping
// the original identities lets a later SIGKILL reach survivors of SIGHUP/TERM
// without signalling unrelated processes that reused an old PID.
func (t *Tree) Signal(sig syscall.Signal) {
	if t.root <= 0 {
		return
	}
	if t.fallback {
		if err := syscall.Kill(-t.root, sig); err != nil {
			_ = syscall.Kill(t.root, sig)
		}
		return
	}
	t.refresh()
	for pid, p := range t.members {
		if pid != t.root {
			signalProcess(p, sig)
		}
	}
	if p, ok := t.members[t.root]; ok {
		// Retain group signalling as a fallback when Android permits reading
		// our root's stat but hides some descendants from procfs enumeration.
		if current, ok := readProcess(p.pid); ok && current.start == p.start && current.group == t.root {
			_ = syscall.Kill(-t.root, sig)
		}
		signalProcess(p, sig)
	}
}

func signalProcess(p process, sig syscall.Signal) {
	if current, ok := readProcess(p.pid); ok && current.start == p.start {
		_ = syscall.Kill(p.pid, sig)
	}
}

func (t *Tree) refresh() {
	all := make(map[int]process)
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if p, ok := readProcess(pid); ok {
			all[pid] = p
		}
	}
	// Some Android versions restrict listing /proc. The per-process children
	// files still let us walk our own descendants, including other groups.
	for _, known := range t.members {
		p, ok := readProcess(known.pid)
		if !ok || p.start != known.start {
			continue
		}
		all[p.pid] = p
		readChildren(p.pid, all)
	}
	owned := make(map[int]bool)
	groupOwned, sessionOwned := false, false
	for pid, known := range t.members {
		if p, ok := all[pid]; ok && p.start == known.start {
			owned[pid] = true
			groupOwned = groupOwned || p.group == t.root
			sessionOwned = sessionOwned || p.session == t.root
		}
	}
	for pid, p := range all {
		if (groupOwned && p.group == t.root) || (sessionOwned && p.session == t.root) {
			owned[pid] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for pid, p := range all {
			if !owned[pid] && owned[p.parent] {
				owned[pid] = true
				changed = true
			}
		}
	}
	for pid := range owned {
		t.members[pid] = all[pid]
	}
}

func readChildren(pid int, all map[int]process) {
	base := "/proc/" + strconv.Itoa(pid) + "/task/"
	tasks, _ := os.ReadDir(base)
	for _, task := range tasks {
		b, err := os.ReadFile(base + task.Name() + "/children")
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(b)) {
			child, err := strconv.Atoi(field)
			if err != nil || child <= 0 {
				continue
			}
			if _, exists := all[child]; exists {
				continue
			}
			if p, ok := readProcess(child); ok {
				all[child] = p
				readChildren(child, all)
			}
		}
	}
}

func readProcess(pid int) (process, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return process{}, false
	}
	return parseProcess(pid, string(b))
}

func parseProcess(pid int, stat string) (process, bool) {
	// comm may itself contain spaces and parentheses; fields start after its
	// final ')'. Offsets below are relative to state (field 3 in proc_pid_stat).
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return process{}, false
	}
	f := strings.Fields(stat[end+1:])
	if len(f) < 20 {
		return process{}, false
	}
	parent, e1 := strconv.Atoi(f[1])
	group, e2 := strconv.Atoi(f[2])
	session, e3 := strconv.Atoi(f[3])
	start, e4 := strconv.ParseUint(f[19], 10, 64)
	return process{pid: pid, parent: parent, group: group, session: session, start: start},
		e1 == nil && e2 == nil && e3 == nil && e4 == nil
}
