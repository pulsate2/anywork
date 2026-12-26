//go:build linux

package sysmon

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

type procSocket struct {
	PortBinding
	inode string
}

func lookupPort(ctx context.Context, port int) (PortLookup, error) {
	return lookupLinuxPort(ctx, port, func(ctx context.Context, port int) (PortLookup, error) {
		return lookupProcPort(ctx, "/proc", port)
	}, runPortCommand, probeLocalPort)
}

func lookupProcPort(ctx context.Context, root string, port int) (PortLookup, error) {
	var sockets []procSocket
	result := PortLookup{Source: "proc"}
	var firstErr error
	readable := 0
	for _, protocol := range []string{"tcp", "tcp6", "udp", "udp6"} {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		rows, err := readProcSockets(root+"/net/"+protocol, protocol, port)
		if err != nil {
			// IPv6 可被禁用,缺少对应表不属于查询失败。
			if errors.Is(err, os.ErrNotExist) && strings.HasSuffix(protocol, "6") {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		readable++
		sockets = append(sockets, rows...)
	}
	if readable == 0 {
		return result, fmt.Errorf("无法读取系统端口信息: %w", firstErr)
	}
	if firstErr != nil {
		result.Limited = true
		result.Warning = "部分 TCP/UDP 端口信息无法读取，查询结果可能不完整"
	}
	if len(sockets) == 0 {
		return result, nil
	}
	// 同一 socket 可能被多个进程继承,每个持有者都需要显示,但同进程的重复 fd 只计一次。
	owners := make(map[string]map[int]bool)
	for _, s := range sockets {
		if s.inode != "0" {
			owners[s.inode] = make(map[int]bool)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return result, fmt.Errorf("无法读取系统进程信息: %w", err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		dir := root + "/" + entry.Name() + "/fd"
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // 权限受限或进程已退出,仍然保留没有应用信息的端口记录。
		}
		for _, fd := range fds {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			link, err := os.Readlink(dir + "/" + fd.Name())
			if err != nil || !strings.HasPrefix(link, "socket:[") || !strings.HasSuffix(link, "]") {
				continue
			}
			inode := strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")
			if pids, ok := owners[inode]; ok {
				pids[pid] = true
			}
		}
	}
	processes := make(map[int]Process)
	for _, s := range sockets {
		if len(owners[s.inode]) == 0 {
			result.Bindings = append(result.Bindings, s.PortBinding)
			continue
		}
		for pid := range owners[s.inode] {
			p, ok := processes[pid]
			if !ok {
				p = Process{PID: pid}
				if raw, exists := readProcStat(pid); exists {
					p.Name = raw.name
					enrich(&p)
				}
				processes[pid] = p
			}
			b := s.PortBinding
			b.PID, b.Name, b.Cmd, b.User = pid, p.Name, p.Cmd, p.User
			result.Bindings = append(result.Bindings, b)
		}
	}
	return result, nil
}

func readProcSockets(path, protocol string, port int) ([]procSocket, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []procSocket
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 {
			continue
		}
		local, localPort, ok := procSocketAddress(fields[1])
		if !ok || localPort != port {
			continue
		}
		remote, _, ok := procSocketAddress(fields[2])
		if !ok {
			continue
		}
		state := fields[3]
		if strings.HasPrefix(protocol, "udp") {
			state = "BOUND"
		} else if n, err := strconv.ParseUint(state, 16, 8); err == nil {
			states := [...]string{"UNKNOWN", "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2", "TIME_WAIT", "CLOSE", "CLOSE_WAIT", "LAST_ACK", "LISTEN", "CLOSING", "NEW_SYN_RECV"}
			if int(n) < len(states) {
				state = states[n]
			}
		}
		out = append(out, procSocket{PortBinding: PortBinding{
			Protocol: strings.ToUpper(protocol), LocalAddress: local, RemoteAddress: remote, State: state,
		}, inode: fields[9]})
	}
	return out, scanner.Err()
}

func procSocketAddress(value string) (string, int, bool) {
	host, portText, ok := strings.Cut(value, ":")
	if !ok || (len(host) != 8 && len(host) != 32) {
		return "", 0, false
	}
	ip, err := hex.DecodeString(host)
	if err != nil {
		return "", 0, false
	}
	// /proc/net 的每个 32 位地址字使用主机字节序,IPv6 也需要逐字转换。
	for i := 0; i < len(ip); i += 4 {
		word := binary.NativeEndian.Uint32(ip[i : i+4])
		binary.BigEndian.PutUint32(ip[i:i+4], word)
	}
	port, err := strconv.ParseUint(portText, 16, 16)
	if err != nil {
		return "", 0, false
	}
	return net.JoinHostPort(net.IP(ip).String(), strconv.Itoa(int(port))), int(port), true
}
