//go:build windows

package sysmon

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
)

func lookupPort(ctx context.Context, port int) (PortLookup, error) {
	// -n 保持数字地址,-o 给出 PID;固定参数且不经 shell,不把用户输入拼入命令。
	out, err := exec.CommandContext(ctx, "netstat.exe", "-ano").Output()
	if err != nil {
		if ctx.Err() != nil {
			return PortLookup{}, ctx.Err()
		}
		return PortLookup{}, fmt.Errorf("无法读取系统端口信息: %w", err)
	}
	result := PortLookup{Source: "netstat"}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || (fields[0] != "TCP" && fields[0] != "UDP") {
			continue
		}
		_, portText, err := net.SplitHostPort(fields[1])
		if err != nil || portText != strconv.Itoa(port) {
			continue
		}
		pid, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil || pid < 0 {
			continue
		}
		b := PortBinding{Protocol: fields[0], LocalAddress: fields[1], RemoteAddress: fields[2], PID: pid, State: "BOUND"}
		if b.Protocol == "TCP" {
			if len(fields) != 5 {
				continue
			}
			b.State = fields[3]
		}
		result.Bindings = append(result.Bindings, b)
	}
	if len(result.Bindings) == 0 {
		return result, nil
	}
	wanted := make(map[int]Process)
	for _, b := range result.Bindings {
		wanted[b.PID] = Process{PID: b.PID}
	}
	for _, raw := range readProcs() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if _, ok := wanted[raw.pid]; !ok || raw.pid == 0 {
			continue
		}
		p := Process{PID: raw.pid, Name: raw.name}
		enrich(&p)
		wanted[p.PID] = p
	}
	for i := range result.Bindings {
		b := &result.Bindings[i]
		p := wanted[b.PID]
		b.Name, b.Cmd, b.User = p.Name, p.Cmd, p.User
	}
	return result, nil
}
