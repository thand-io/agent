// Package localaccounts lists the human login accounts on this machine, so
// an agent can advertise which local accounts local sudo could target.
//
// The list is advisory. The server uses it to resolve and offer a target
// account, but the agent and the macOS broker check the chosen account again
// (exists, not denied, inside the allowed UID range) before they act.
package localaccounts

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Account is one local login account.
type Account struct {
	Username string `json:"username"`
	UID      int    `json:"uid"`
	Admin    bool   `json:"admin,omitempty"`
}

// DefaultDeniedUsernames are never offered or granted.
var DefaultDeniedUsernames = []string{"root", "daemon", "nobody"}

// MinimumUID returns the lowest UID treated as a human account on goos.
func MinimumUID(goos string) int {
	if goos == "darwin" {
		return 500
	}
	return 1000
}

// List returns this machine's human login accounts, sorted by username.
func List() ([]Account, error) {
	switch runtime.GOOS {
	case "darwin":
		return listDarwin(runCommand)
	case "linux":
		passwd, err := os.ReadFile("/etc/passwd")
		if err != nil {
			return nil, fmt.Errorf("reading /etc/passwd: %w", err)
		}
		group, err := os.ReadFile("/etc/group")
		if err != nil {
			group = nil
		}
		return ParseLinux(string(passwd), string(group)), nil
	default:
		return nil, fmt.Errorf("listing local accounts is not supported on %s", runtime.GOOS)
	}
}

func runCommand(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}

func listDarwin(run func(string, ...string) (string, error)) ([]Account, error) {
	users, err := run("/usr/bin/dscl", ".", "-list", "/Users", "UniqueID")
	if err != nil {
		return nil, fmt.Errorf("listing macOS users: %w", err)
	}
	admins, err := run("/usr/bin/dscl", ".", "-read", "/Groups/admin", "GroupMembership")
	if err != nil {
		admins = ""
	}
	return ParseDarwin(users, admins), nil
}

// ParseDarwin parses `dscl . -list /Users UniqueID` output and the admin
// group's `GroupMembership` line.
func ParseDarwin(usersOutput, adminOutput string) []Account {
	admins := map[string]bool{}
	for _, line := range strings.Split(adminOutput, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && strings.HasPrefix(fields[0], "GroupMembership") {
			for _, name := range fields[1:] {
				admins[name] = true
			}
		}
	}

	var accounts []Account
	for _, line := range strings.Split(usersOutput, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		uid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		accounts = appendIfHuman(accounts, "darwin", fields[0], uid, "", admins[fields[0]])
	}
	return sortAccounts(accounts)
}

// ParseLinux parses /etc/passwd and /etc/group. Members of sudo, wheel or
// admin are marked as admins.
func ParseLinux(passwd, group string) []Account {
	admins := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(group))
	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), ":")
		if len(parts) < 4 {
			continue
		}
		switch parts[0] {
		case "sudo", "wheel", "admin":
			for _, name := range strings.Split(parts[3], ",") {
				if name = strings.TrimSpace(name); name != "" {
					admins[name] = true
				}
			}
		}
	}

	var accounts []Account
	scanner = bufio.NewScanner(strings.NewReader(passwd))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 7 {
			continue
		}
		uid, err := strconv.Atoi(parts[2])
		if err != nil {
			continue
		}
		accounts = appendIfHuman(accounts, "linux", parts[0], uid, parts[6], admins[parts[0]])
	}
	return sortAccounts(accounts)
}

func appendIfHuman(accounts []Account, goos, name string, uid int, shell string, admin bool) []Account {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, "_") || IsDenied(name, nil) {
		return accounts
	}
	if uid < MinimumUID(goos) || uid >= 65534 {
		return accounts
	}
	if strings.HasSuffix(shell, "/nologin") || strings.HasSuffix(shell, "/false") {
		return accounts
	}
	return append(accounts, Account{Username: name, UID: uid, Admin: admin})
}

// IsDenied reports whether name is a default or extra denied username.
func IsDenied(name string, extra []string) bool {
	for _, denied := range append(append([]string(nil), DefaultDeniedUsernames...), extra...) {
		if strings.EqualFold(strings.TrimSpace(denied), name) {
			return true
		}
	}
	return false
}

// Contains reports whether accounts has username (exact match).
func Contains(accounts []Account, username string) bool {
	for _, account := range accounts {
		if account.Username == username {
			return true
		}
	}
	return false
}

func sortAccounts(accounts []Account) []Account {
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].Username < accounts[j].Username })
	return accounts
}
