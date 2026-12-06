package main

// REQ-014 (autobyteus-661 PC-F1): the program opens no port on the computer's network interfaces. Its only TCP
// listener on the computer is the relay on 127.0.0.1; the node's private address lives inside the userspace network.
// These helpers list the TCP sockets a process listens on, the way each platform's own tools show them.

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// listeningAddresses returns the local addresses ("host:port") of the TCP sockets process pid listens on.
func listeningAddresses(pid int) ([]string, error) {
	switch runtime.GOOS {
	case "darwin":
		return listeningDarwin(pid)
	case "linux":
		return listeningLinux(pid)
	case "windows":
		return listeningWindows(pid)
	}
	return nil, fmt.Errorf("no socket listing on %s", runtime.GOOS)
}

// isLoopback: a listener only this computer can reach.
func isLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// darwin: lsof, as an owner would look ("n*:50584" is every interface).
func listeningDarwin(pid int) ([]string, error) {
	out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN", "-Fn").Output()
	if err != nil && len(out) == 0 {
		// lsof exits 1 when the process has no such socket.
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("lsof: %v", err)
	}
	var addresses []string
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "n"); ok && strings.Contains(name, ":") {
			i := strings.LastIndex(name, ":")
			h := strings.Trim(name[:i], "[]")
			if h == "*" {
				h = "0.0.0.0"
			}
			addresses = append(addresses, net.JoinHostPort(h, name[i+1:]))
		}
	}
	return addresses, nil
}

// linux: the process's socket inodes (/proc/<pid>/fd), matched with the LISTEN rows of /proc/<pid>/net/tcp{,6}.
// A socket bound to a device (SO_BINDTODEVICE) shows its plain address here, so this check is the stricter one.
func listeningLinux(pid int) ([]string, error) {
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return nil, err
	}
	inodes := map[string]bool{}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(fmt.Sprintf("/proc/%d/fd", pid), fd.Name()))
		if inode, ok := strings.CutPrefix(target, "socket:["); err == nil && ok {
			inodes[strings.TrimSuffix(inode, "]")] = true
		}
	}
	var addresses []string
	for _, table := range []string{"tcp", "tcp6"} {
		file, err := os.Open(fmt.Sprintf("/proc/%d/net/%s", pid, table))
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		scanner.Scan() // header
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 10 || fields[3] != "0A" || !inodes[fields[9]] {
				continue
			}
			address, err := procAddress(fields[1])
			if err != nil {
				file.Close()
				return nil, err
			}
			addresses = append(addresses, address)
		}
		file.Close()
	}
	return addresses, nil
}

// procAddress decodes /proc/net/tcp's "0100007F:1F40" (each 32-bit word in host byte order, little-endian here).
func procAddress(field string) (string, error) {
	hexIP, hexPort, ok := strings.Cut(field, ":")
	raw, err := hex.DecodeString(hexIP)
	if !ok || err != nil || (len(raw) != 4 && len(raw) != 16) {
		return "", fmt.Errorf("bad address %q", field)
	}
	ip := make(net.IP, len(raw))
	for word := 0; word < len(raw); word += 4 {
		for i := 0; i < 4; i++ {
			ip[word+i] = raw[word+3-i]
		}
	}
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return "", fmt.Errorf("bad port %q", field)
	}
	return net.JoinHostPort(ip.String(), strconv.FormatUint(port, 10)), nil
}

// windows: netstat's LISTENING rows owned by pid ("TCP  0.0.0.0:50584  0.0.0.0:0  LISTENING  1234").
func listeningWindows(pid int) ([]string, error) {
	out, err := exec.Command("netstat", "-ano", "-p", "TCP").Output()
	if err != nil {
		return nil, fmt.Errorf("netstat: %v", err)
	}
	out6, err := exec.Command("netstat", "-ano", "-p", "TCPv6").Output()
	if err != nil {
		return nil, fmt.Errorf("netstat: %v", err)
	}
	var addresses []string
	for _, line := range strings.Split(string(out)+"\n"+string(out6), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 5 && fields[3] == "LISTENING" && fields[4] == strconv.Itoa(pid) {
			i := strings.LastIndex(fields[1], ":")
			addresses = append(addresses, net.JoinHostPort(strings.Trim(fields[1][:i], "[]"), fields[1][i+1:]))
		}
	}
	return addresses, nil
}
