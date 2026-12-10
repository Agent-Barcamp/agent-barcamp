package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// PIDAlive reports whether a process with pid exists.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ParentPID returns a process's parent from /proc on Linux and from ps
// elsewhere; 0 when unknown.
func ParentPID(pid int) int {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		// the command name in parentheses may hold spaces; fields follow the last ')'
		if i := strings.LastIndexByte(string(data), ')'); i >= 0 {
			fields := strings.Fields(string(data[i+1:]))
			if len(fields) > 1 {
				ppid, _ := strconv.Atoi(fields[1])
				return ppid
			}
		}
		return 0
	}
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	ppid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return ppid
}

// CommandName returns a process's command name; "" when unknown.
func CommandName(pid int) string {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm"); err == nil {
		return strings.TrimSpace(string(data))
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSpace(string(out)))
}

// Ancestors returns pid and its ancestors, nearest first, up to 32.
func Ancestors(pid int) []int {
	var out []int
	for pid > 1 && len(out) < 32 {
		out = append(out, pid)
		pid = ParentPID(pid)
	}
	return out
}
