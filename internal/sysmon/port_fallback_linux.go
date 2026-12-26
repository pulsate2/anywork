//go:build linux

package sysmon

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"lightremote/internal/executil"
)

type portReader func(context.Context, int) (PortLookup, error)
type portRunner func(context.Context, string, ...string) ([]byte, []byte, error)

// Android 可能禁止 /proc/net;备用工具可能使用可用的系统接口。
// 工具也受权限限制时只做 TCP 连通性检测,绝不从命令行参数猜 PID。
func lookupLinuxPort(ctx context.Context, port int, proc portReader, run portRunner, probe portReader) (PortLookup, error) {
	initial, err := proc(ctx, port)
	if ctx.Err() != nil {
		return PortLookup{}, ctx.Err()
	}
	if err == nil && !initial.Limited && (len(initial.Bindings) == 0 || allPortOwnersKnown(initial.Bindings)) {
		return initial, nil
	}
	var best *PortLookup
	if err == nil && len(initial.Bindings) > 0 {
		best = &initial
	}
	portText := strconv.Itoa(port)
	commands := []struct {
		name  string
		args  []string
		parse func(string, int) ([]PortBinding, bool)
	}{
		{"ss", []string{"-H", "-n", "-a", "-t", "-u", "-p"}, parseSSPort},
		{"lsof", []string{"-nP", "-i", ":" + portText, "-FpcufPnT"}, parseLsofPort},
		{"netstat", []string{"-a", "-n", "-t", "-u", "-p"}, parseNetstatPort},
	}
	for _, command := range commands {
		out, stderr, commandErr := run(ctx, command.name, command.args...)
		if ctx.Err() != nil {
			return PortLookup{}, ctx.Err()
		}
		bindings, recognized := command.parse(string(out), port)
		if !recognized || portToolDenied(string(out)) {
			continue
		}
		if len(bindings) == 0 && (commandErr != nil || len(bytes.TrimSpace(stderr)) != 0) {
			continue
		}
		candidate := PortLookup{Source: command.name, Bindings: bindings, Limited: commandErr != nil || len(bytes.TrimSpace(stderr)) != 0}
		if candidate.Limited {
			candidate.Warning = "系统工具只能读取部分端口信息，结果可能不完整"
		}
		fillPortProcesses(candidate.Bindings)
		if len(bindings) == 0 && best == nil {
			return candidate, nil
		}
		if allPortOwnersKnown(bindings) && len(bindings) > 0 {
			return candidate, nil
		}
		if len(bindings) > 0 && (best == nil || knownPortOwners(bindings) > knownPortOwners(best.Bindings)) {
			best = &candidate
		}
	}
	if best != nil {
		return *best, nil
	}
	return probe(ctx, port)
}

func knownPortOwners(bindings []PortBinding) int {
	n := 0
	for _, b := range bindings {
		if b.PID > 0 {
			n++
		}
	}
	return n
}

func allPortOwnersKnown(bindings []PortBinding) bool {
	return knownPortOwners(bindings) == len(bindings)
}

type portOutput struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *portOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.overflow = true
	}
	b.Buffer.Write(p)
	return n, nil
}

func runPortCommand(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, stderr := &portOutput{limit: 2 << 20}, &portOutput{limit: 16 << 10}
	cmd.Stdout, cmd.Stderr = out, stderr
	err := executil.Run(cmd)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if out.overflow || stderr.overflow {
		return nil, nil, errors.New("端口工具输出超出上限")
	}
	return out.Bytes(), stderr.Bytes(), err
}

func portToolDenied(out string) bool {
	out = strings.ToLower(out)
	for _, text := range []string{"permission denied", "operation not permitted", "cannot open", "can't open", "usage:", "invalid option", "unrecognized option"} {
		if strings.Contains(out, text) {
			return true
		}
	}
	return false
}

func portToolAddress(text string) (string, int, bool) {
	index := strings.LastIndexByte(text, ':')
	if index < 0 {
		return "", 0, false
	}
	host, portText := strings.Trim(text[:index], "[]"), text[index+1:]
	if host == "" {
		host = "::"
	}
	if portText == "*" {
		return net.JoinHostPort(host, "*"), 0, true
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, false
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), port, true
}

var ssPortPID = regexp.MustCompile(`\("(?:[^"\\]|\\.)*",pid=(\d+),fd=\d+\)`)

func parseSSPort(out string, port int) ([]PortBinding, bool) {
	var bindings []PortBinding
	recognized := strings.TrimSpace(out) == ""
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && f[0] == "Netid" {
			recognized = true
		}
		if len(f) < 6 || (!strings.HasPrefix(f[0], "tcp") && !strings.HasPrefix(f[0], "udp")) {
			continue
		}
		recognized = true
		local, localPort, ok := portToolAddress(f[4])
		if !ok || localPort != port {
			continue
		}
		remote, _, ok := portToolAddress(f[5])
		if !ok {
			continue
		}
		base := PortBinding{Protocol: strings.ToUpper(f[0]), LocalAddress: local, RemoteAddress: remote, State: f[1]}
		seen := make(map[int]bool)
		for _, match := range ssPortPID.FindAllStringSubmatch(strings.Join(f[6:], " "), -1) {
			pid, _ := strconv.Atoi(match[1])
			if pid <= 0 || seen[pid] {
				continue
			}
			seen[pid] = true
			b := base
			b.PID = pid
			bindings = append(bindings, b)
		}
		if len(seen) == 0 {
			bindings = append(bindings, base)
		}
	}
	return bindings, recognized
}

func parseNetstatPort(out string, port int) ([]PortBinding, bool) {
	var bindings []PortBinding
	recognized := false
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if strings.HasPrefix(line, "Active Internet connections") || (len(f) > 0 && f[0] == "Proto") {
			recognized = true
		}
		if len(f) < 6 || (!strings.HasPrefix(f[0], "tcp") && !strings.HasPrefix(f[0], "udp")) {
			continue
		}
		recognized = true
		local, localPort, ok := portToolAddress(f[3])
		if !ok || localPort != port {
			continue
		}
		remote, _, ok := portToolAddress(f[4])
		if !ok {
			continue
		}
		b := PortBinding{Protocol: strings.ToUpper(f[0]), LocalAddress: local, RemoteAddress: remote, State: "BOUND"}
		if len(f) >= 7 {
			b.State = f[5]
		}
		for _, field := range f[5:] {
			pid, name, ok := strings.Cut(field, "/")
			if !ok {
				continue
			}
			if id, err := strconv.Atoi(pid); err == nil && id > 0 {
				b.PID, b.Name = id, name
				break
			}
		}
		bindings = append(bindings, b)
	}
	return bindings, recognized
}

func parseLsofPort(out string, port int) ([]PortBinding, bool) {
	var bindings []PortBinding
	var current PortBinding
	pid, name, user := 0, "", ""
	recognized := false
	flush := func() {
		if current.LocalAddress != "" {
			bindings = append(bindings, current)
		}
		current = PortBinding{}
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			flush()
			pid, _ = strconv.Atoi(line[1:])
			name, user = "", ""
			recognized = pid > 0
		case 'c':
			name = line[1:]
		case 'u':
			user = line[1:]
		case 'f':
			flush()
		case 'P':
			current.Protocol = line[1:]
		case 'n':
			endpoints := strings.SplitN(line[1:], "->", 2)
			local, localPort, ok := portToolAddress(endpoints[0])
			if !ok || localPort != port {
				continue
			}
			current.PID, current.Name, current.User = pid, name, user
			current.LocalAddress, current.State = local, "BOUND"
			if len(endpoints) == 2 {
				current.RemoteAddress, _, _ = portToolAddress(endpoints[1])
			}
		case 'T':
			if strings.HasPrefix(line, "TST=") {
				current.State = strings.TrimPrefix(line, "TST=")
			}
		}
	}
	flush()
	return bindings, recognized
}

func fillPortProcesses(bindings []PortBinding) {
	cache := make(map[int]Process)
	for i := range bindings {
		b := &bindings[i]
		if b.PID <= 0 {
			continue
		}
		p, exists := cache[b.PID]
		if !exists {
			p = Process{PID: b.PID}
			if raw, ok := readProcStat(b.PID); ok {
				p.Name = raw.name
				enrich(&p)
			}
			cache[b.PID] = p
		}
		if p.Name != "" {
			b.Name, b.Cmd, b.User = p.Name, p.Cmd, p.User
		}
	}
}

func probeLocalPort(ctx context.Context, port int) (PortLookup, error) {
	result := PortLookup{Source: "probe", Limited: true, Warning: "系统限制或缺少可用查询工具，已降级为本机 TCP 连通性检测，无法确定应用归属或 UDP 占用；未探测到监听也不代表端口空闲"}
	for _, host := range []string{"127.0.0.1", "::1"} {
		if ctx.Err() != nil {
			return PortLookup{}, ctx.Err()
		}
		address := net.JoinHostPort(host, strconv.Itoa(port))
		dialer := net.Dialer{Timeout: 300 * time.Millisecond}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			continue
		}
		conn.Close()
		result.Bindings = append(result.Bindings, PortBinding{Protocol: "TCP", LocalAddress: address, State: "LISTEN"})
	}
	if ctx.Err() != nil {
		return PortLookup{}, ctx.Err()
	}
	return result, nil
}
