package terminal

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ConPTY 没有 Unix 的前台进程组,按 shell 的子进程树寻找正在执行的程序。
func foregroundProgram(pid int) string {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(snapshot)

	type process struct {
		pid, parent uint32
		name        string
	}
	var processes []process
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if strings.EqualFold(name, "conhost.exe") || strings.EqualFold(name, "OpenConsole.exe") {
			continue
		}
		processes = append(processes, process{entry.ProcessID, entry.ParentProcessID, name})
	}
	depths := map[uint32]int{uint32(pid): 0}
	name, bestDepth, bestPID := "", -1, uint32(0)
	for changed := true; changed; {
		changed = false
		for _, p := range processes {
			depth, known := depths[p.pid]
			if !known {
				parentDepth, owned := depths[p.parent]
				if !owned {
					continue
				}
				depth = parentDepth + 1
				depths[p.pid] = depth
				changed = true
			}
			if depth > bestDepth || (depth == bestDepth && p.pid < bestPID) {
				name, bestDepth, bestPID = p.name, depth, p.pid
			}
		}
	}
	if bestDepth <= 0 {
		return ""
	}
	return name
}
