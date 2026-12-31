//go:build linux

package sysmon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func readResourceLimits() *ResourceLimits {
	cgroup, _ := os.ReadFile("/proc/self/cgroup")
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	limits := readCgroupLimits(string(cgroup), string(mounts))
	if limits.CPU.State == "limited" && cores() > 0 && limits.CPU.Value >= float64(cores()) {
		limits.CPU = ResourceLimit{State: "unlimited"}
	}
	for _, name := range []string{"/.dockerenv", "/run/.containerenv", "/run/systemd/container"} {
		if _, err := os.Stat(name); err == nil {
			limits.Container = true
		}
	}
	if os.Getenv("container") != "" {
		limits.Container = true
	}
	for _, marker := range []string{"docker", "kubepods", "containerd", "libpod", "/lxc/", "/lxc.payload."} {
		if strings.Contains(string(cgroup), marker) {
			limits.Container = true
		}
	}
	if limits.Container || limits.CPU.State == "limited" && cores() > 0 && limits.CPU.Value < float64(cores()) || limits.Memory.State == "limited" ||
		limits.Swap.State == "limited" || limits.MemorySwap != nil && limits.MemorySwap.State == "limited" {
		return &limits
	}
	return nil
}

type cgroupLocation struct {
	dir, mount  string
	v2          bool
	controllers string
}

// cgroupLocations 将进程路径映射到实际挂载点。兼容独立 cgroup namespace、
// 子树挂载和 v1 合并控制器;只访问挂载点以内的可见父组。
func cgroupLocations(cgroup, mountinfo string) []cgroupLocation {
	var out []cgroupLocation
	for _, line := range strings.Split(mountinfo, "\n") {
		left, right, ok := strings.Cut(line, " - ")
		lf, rf := strings.Fields(left), strings.Fields(right)
		if !ok || len(lf) < 5 || len(rf) < 3 || rf[0] != "cgroup" && rf[0] != "cgroup2" {
			continue
		}
		root, mount := unescapeMountPath(lf[3]), unescapeMountPath(lf[4])
		if !filepath.IsAbs(root) || !filepath.IsAbs(mount) {
			continue
		}
		root, mount = filepath.Clean(root), filepath.Clean(mount)
		for _, entry := range strings.Split(cgroup, "\n") {
			f := strings.SplitN(entry, ":", 3)
			if len(f) != 3 || !strings.HasPrefix(f[2], "/") {
				continue
			}
			v2 := rf[0] == "cgroup2"
			if v2 != (f[0] == "0" && f[1] == "") || !v2 && !controllersOverlap(f[1], rf[2]) {
				continue
			}
			path := filepath.Clean(f[2])
			if path != f[2] { // 不把不可见的 ../ 路径误映射到别的组。
				continue
			}
			var rel string
			switch {
			case root == "/":
				rel = strings.TrimPrefix(path, "/")
			case path == root:
			case strings.HasPrefix(path, root+"/"):
				rel = strings.TrimPrefix(path, root+"/")
			case path == "/": // namespace 根对应挂载子树根。
			default:
				continue
			}
			out = append(out, cgroupLocation{dir: filepath.Join(mount, rel), mount: mount, v2: v2, controllers: f[1]})
		}
	}
	return out
}

func unescapeMountPath(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

func controllersOverlap(a, b string) bool {
	for _, controller := range strings.Split(a, ",") {
		if hasController(b, controller) {
			return true
		}
	}
	return false
}

func hasController(list, controller string) bool {
	return strings.Contains(","+list+",", ","+controller+",")
}

func readCgroupLimits(cgroup, mounts string) ResourceLimits {
	limits := ResourceLimits{
		CPU: ResourceLimit{State: "unknown"}, Memory: ResourceLimit{State: "unknown"},
		Swap: ResourceLimit{State: "unknown"}, Disk: ResourceLimit{State: "unknown"},
	}
	for _, loc := range cgroupLocations(cgroup, mounts) {
		for dir := loc.dir; ; dir = filepath.Dir(dir) {
			if loc.v2 {
				mergeLimit(&limits.CPU, readCPULimit(dir, true))
				mergeLimit(&limits.CPU, readCPUSetLimit(dir, true, "cpuset.cpus.effective", "cpuset.cpus"))
				mergeLimit(&limits.Memory, readByteLimit(dir, "memory.max", false))
				mergeLimit(&limits.Swap, readByteLimit(dir, "memory.swap.max", false))
			} else {
				if hasController(loc.controllers, "cpu") {
					mergeLimit(&limits.CPU, readCPULimit(dir, false))
				}
				if hasController(loc.controllers, "cpuset") {
					mergeLimit(&limits.CPU, readCPUSetLimit(dir, false, "cpuset.effective_cpus", "cpuset.cpus"))
				}
				if hasController(loc.controllers, "memory") {
					mergeLimit(&limits.Memory, readByteLimit(dir, "memory.limit_in_bytes", true))
					combined := readByteLimit(dir, "memory.memsw.limit_in_bytes", true)
					if combined.State != "unknown" {
						if limits.MemorySwap == nil {
							limits.MemorySwap = &ResourceLimit{State: "unknown"}
						}
						mergeLimit(limits.MemorySwap, combined)
					}
				}
			}
			if dir == loc.mount {
				break
			}
		}
	}
	return limits
}

func mergeLimit(dst *ResourceLimit, src ResourceLimit) {
	if src.State == "limited" && (dst.State != "limited" || src.Value < dst.Value || src.Value == dst.Value && !dst.usageOK && src.usageOK) ||
		dst.State == "unknown" && src.State == "unlimited" {
		*dst = src
	}
}

func readUsage(dir, name string) *float64 {
	n, err := strconv.ParseUint(readLimitText(dir, name), 10, 64)
	if err != nil {
		return nil
	}
	used := float64(n) / (1 << 20)
	return &used
}

func attachCPUUsage(limit ResourceLimit, dir string, v2 bool) ResourceLimit {
	limit.usageKey = dir
	if v2 {
		for _, line := range strings.Split(readLimitText(dir, "cpu.stat"), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[0] == "usage_usec" {
				n, err := strconv.ParseUint(f[1], 10, 64)
				if err == nil && n <= ^uint64(0)/1000 {
					limit.usageNS, limit.usageOK = n*1000, true
				}
			}
		}
	} else {
		n, err := strconv.ParseUint(readLimitText(dir, "cpuacct.usage"), 10, 64)
		limit.usageNS, limit.usageOK = n, err == nil
	}
	return limit
}

func readLimitText(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b))
}

func readByteLimit(dir, name string, v1 bool) ResourceLimit {
	s := readLimitText(dir, name)
	if s == "max" || v1 && s == "-1" {
		return ResourceLimit{State: "unlimited"}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return ResourceLimit{State: "unknown"}
	}
	// v1 用接近 LONG_MAX、按页对齐的值表示无限,不能显示成数万亿 MB。
	if v1 && n >= 1<<60 {
		return ResourceLimit{State: "unlimited"}
	}
	limit := ResourceLimit{State: "limited", Value: float64(n) / (1 << 20)}
	usageName := map[string]string{
		"memory.max": "memory.current", "memory.swap.max": "memory.swap.current",
		"memory.limit_in_bytes": "memory.usage_in_bytes", "memory.memsw.limit_in_bytes": "memory.memsw.usage_in_bytes",
	}[name]
	if usageName != "" {
		limit.Used = readUsage(dir, usageName)
	}
	return limit
}

func readCPULimit(dir string, v2 bool) ResourceLimit {
	var quota, period string
	if v2 {
		f := strings.Fields(readLimitText(dir, "cpu.max"))
		if len(f) != 2 {
			return ResourceLimit{State: "unknown"}
		}
		quota, period = f[0], f[1]
	} else {
		quota, period = readLimitText(dir, "cpu.cfs_quota_us"), readLimitText(dir, "cpu.cfs_period_us")
	}
	p, err := strconv.ParseUint(period, 10, 64)
	if err != nil || p == 0 {
		return ResourceLimit{State: "unknown"}
	}
	if quota == "max" || quota == "-1" {
		return ResourceLimit{State: "unlimited"}
	}
	q, err := strconv.ParseUint(quota, 10, 64)
	if err != nil || q == 0 {
		return ResourceLimit{State: "unknown"}
	}
	return attachCPUUsage(ResourceLimit{State: "limited", Value: float64(q) / float64(p)}, dir, v2)
}

func readCPUSetLimit(dir string, v2 bool, names ...string) ResourceLimit {
	for _, name := range names {
		if n := cpuSetCount(readLimitText(dir, name)); n > 0 {
			return attachCPUUsage(ResourceLimit{State: "limited", Value: float64(n)}, dir, v2)
		}
	}
	return ResourceLimit{State: "unknown"}
}

func cpuSetCount(s string) int {
	count, prev := 0, -1
	for _, part := range strings.Split(s, ",") {
		first, last, isRange := strings.Cut(part, "-")
		start, err := strconv.Atoi(first)
		if err != nil || start < 0 || start <= prev {
			return 0
		}
		end := start
		if isRange {
			end, err = strconv.Atoi(last)
			if err != nil || end < start {
				return 0
			}
		}
		// Linux CPU 编号远小于此值,也避免畸形输入整数溢出。
		if end > 1<<20 {
			return 0
		}
		count += end - start + 1
		prev = end
	}
	return count
}
