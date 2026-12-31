//go:build windows
// +build windows

package process

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func killProcessOnPort(port int) (bool, error) {
	netstatCtx, netstatCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer netstatCancel()
	cmd := exec.CommandContext(netstatCtx, "netstat", "-aon")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	outBytes, err := cmd.Output()
	if err != nil {
		return false, err
	}

	out := string(outBytes)
	pattern := regexp.MustCompile(fmt.Sprintf(`(?i):%d\s+.*LISTENING\s+(\d+)`, port))
	matches := pattern.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return false, nil
	}

	pids := make(map[int]bool)
	currentPID := os.Getpid()
	for _, m := range matches {
		if len(m) >= 2 {
			pid, err := strconv.Atoi(m[1])
			if err == nil && pid > 4 && pid != currentPID {
				pids[pid] = true
			}
		}
	}

	if len(pids) == 0 {
		return false, nil
	}

	killedAny := false
	for pid := range pids {
		// Inspect process info
		tlCtx, tlCancel := context.WithTimeout(context.Background(), 5*time.Second)
		tlCmd := exec.CommandContext(tlCtx, "tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH")
		tlCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		tlOutBytes, err := tlCmd.Output()
		tlCancel()
		if err != nil {
			continue
		}
		procInfo := string(tlOutBytes)
		procLower := strings.ToLower(procInfo)

		shouldKill := false
		if strings.Contains(procLower, "gbf_accelerator") ||
			strings.Contains(procLower, "gbf-accelerator") ||
			strings.Contains(procLower, "gbf_proxy") ||
			strings.Contains(procLower, "gbf-proxy") {
			shouldKill = true
		} else if strings.Contains(procLower, "python") {
			// Query full command line for python scripts
			psCtx, psCancel := context.WithTimeout(context.Background(), 8*time.Second)
			psCmd := exec.CommandContext(psCtx, "powershell", "-NoProfile", "-Command",
				fmt.Sprintf("(Get-CimInstance Win32_Process -Filter 'ProcessId=%d').CommandLine", pid))
			psCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			psOut, err := psCmd.Output()
			psCancel()
			if err == nil {
				cmdLine := strings.ToLower(string(psOut))
				// Strictly require GBF association alongside known entrypoint to prevent killing unrelated python processes
				if strings.Contains(cmdLine, "gbf") {
					for _, target := range []string{"gbf_proxy", "app_main", "gui_main", "gbfaccelerator", "gbf-proxy", "proxy.py"} {
						if strings.Contains(cmdLine, target) {
							shouldKill = true
							break
						}
					}
				}
			}
		}

		if shouldKill {
			killCtx, killCancel := context.WithTimeout(context.Background(), 5*time.Second)
			killCmd := exec.CommandContext(killCtx, "taskkill", "/F", "/PID", strconv.Itoa(pid))
			killCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			if err := killCmd.Run(); err == nil {
				killedAny = true
			}
			killCancel()
		}
	}

	if killedAny {
		time.Sleep(200 * time.Millisecond)
	}

	return killedAny, nil
}
