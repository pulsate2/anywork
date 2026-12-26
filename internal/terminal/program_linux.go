//go:build linux

package terminal

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// foregroundProgram 从 shell 的控制终端取前台进程组,后台作业不会抢走显示。
// Android/Termux 同样走 procfs,优先直接读组长,避免依赖受限的 /proc 枚举。
func foregroundProgram(pid int) string {
	group, ok := processForegroundGroup(pid)
	if !ok || group <= 0 || group == pid {
		// 前台仍是会话自身的 shell 时,没有额外的运行程序可显示。
		return ""
	}
	if name := processProgram(group); name != "" {
		return name
	}
	// 管道的组长可能先退出,其余成员仍在前台运行。
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		member, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		fields := processStatFields(string(data))
		if len(fields) > 2 && fields[0] != "Z" && fields[2] == strconv.Itoa(group) {
			if name := processProgram(member); name != "" {
				return name
			}
		}
	}
	return ""
}

func processForegroundGroup(pid int) (int, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	fields := processStatFields(string(data))
	if len(fields) < 6 {
		return 0, false
	}
	group, err := strconv.Atoi(fields[5]) // tpgid (field 8),相对于 state (field 3)
	return group, err == nil
}

func processStatFields(stat string) []string {
	// comm 中可以有空格和括号,最后一个右括号之后才是固定字段。
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(stat[end+1:])
}

func processProgram(pid int) string {
	base := "/proc/" + strconv.Itoa(pid)
	stat, err := os.ReadFile(base + "/stat")
	if err != nil {
		return ""
	}
	fields := processStatFields(string(stat))
	if len(fields) == 0 || fields[0] == "Z" {
		return ""
	}
	// argv[0] 保留长程序名,避免 comm 的长度限制;不传输命令参数。
	if data, err := os.ReadFile(base + "/cmdline"); err == nil && len(data) > 0 {
		arg, _, _ := strings.Cut(string(data), "\x00")
		if arg != "" {
			return filepath.Base(strings.TrimPrefix(arg, "-"))
		}
	}
	data, _ := os.ReadFile(base + "/comm")
	return strings.TrimSpace(string(data))
}
