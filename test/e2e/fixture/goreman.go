package fixture

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// StopProcess stops the named process managed by goreman
func StopProcess(processName string, t *testing.T) error {
	// Goreman is only usable in local case
	SkipIfAgentInClusterEnvVarIsSet(t)
	cmd := exec.Command("goreman", "run", "stop", processName)
	return cmd.Run()
}

// StartProcess starts the named process managed by goreman
func StartProcess(processName string, t *testing.T) error {
	// Goreman is only usable in local case
	SkipIfAgentInClusterEnvVarIsSet(t)
	cmd := exec.Command("goreman", "run", "start", processName)
	return cmd.Run()
}

// IsProcessRunning returns whether the named process managed by goreman is
// running
func IsProcessRunning(processName string, t *testing.T) bool {
	// Goreman is only usable in local case
	SkipIfAgentInClusterEnvVarIsSet(t)
	out := &bytes.Buffer{}
	cmd := exec.Command("goreman", "run", "status")
	cmd.Stdout = out
	err := cmd.Run()
	if err != nil {
		panic(err)
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		l := sc.Text()
		if len(l) < 2 {
			panic("unknown output")
		}
		switch l[0] {
		case '*':
			// process running
			if l[1:] == processName {
				return true
			}
		case ' ':
			// process not running
			if l[1:] == processName {
				return false
			}
		default:
			panic("unknown output")
		}
	}
	// process not found
	return false
}

const processLogFile = "/tmp/argocd-agent-e2e-process-output.log"

// ProcessLogOffset returns the current end of the shared Goreman log.
func ProcessLogOffset(t testing.TB) int64 {
	t.Helper()
	info, err := os.Stat(processLogFile)
	require.NoError(t, err)
	return info.Size()
}

// VerifyProcessLogs checks if expected messages are present in process logs.
func VerifyProcessLogs(t testing.TB, processName string, requiredMessages []string) {
	t.Helper()
	VerifyProcessLogsSince(t, processName, 0, requiredMessages)
}

// VerifyProcessLogsSince checks output written after the given byte offset.
func VerifyProcessLogsSince(t testing.TB, processName string, offset int64, requiredMessages []string) {
	t.Helper()
	prefix := processName + " | "
	require.Eventually(t, func() bool {
		content, err := os.ReadFile(processLogFile)
		if err != nil {
			t.Logf("reading process log for %s: %v", processName, err)
			return false
		}
		if int64(len(content)) < offset {
			return false
		}
		lines := strings.Split(string(content[offset:]), "\n")
		for _, msg := range requiredMessages {
			found := false
			for _, line := range lines {
				if strings.Contains(line, prefix) && strings.Contains(line, msg) {
					found = true
					break
				}
			}
			if !found {
				t.Logf("expected log not found for %s: %q", processName, msg)
				return false
			}
		}
		return true
	}, 120*time.Second, 5*time.Second, "process %s logs should contain required messages", processName)
}
