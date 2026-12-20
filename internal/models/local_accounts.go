package models

import (
	"fmt"
	"sort"
	"strings"

	"github.com/thand-io/agent/internal/localaccounts"
)

const (
	// TemporalSystemLocalAccountsQueryName returns the local accounts an
	// agent's system workflow advertises.
	TemporalSystemLocalAccountsQueryName = "localAccounts"
	// TemporalSystemUpdateLocalAccountsUpdateName replaces them.
	TemporalSystemUpdateLocalAccountsUpdateName = "updateLocalAccounts"

	// LocalAccountRequester in a role's local.accounts means the requester's
	// own account: the advertised account whose name matches their username
	// or the local part of their email.
	LocalAccountRequester = "requester"
	// LocalAccountAny means any advertised account; the requester picks.
	LocalAccountAny = "*"
)

// RoleLocalAccess is a role's policy for which local account local sudo may
// target. Each entry in Accounts is "requester", "*" or an account name.
// With no policy, the role allows only the requester's own account.
type RoleLocalAccess struct {
	Accounts []string `json:"accounts,omitempty" yaml:"accounts,omitempty" mapstructure:"accounts"`
}

// AllowedLocalAccounts returns the policy entries, defaulting to the
// requester's own account.
func (r *Role) AllowedLocalAccounts() []string {
	if r == nil || r.Local == nil || len(r.Local.Accounts) == 0 {
		return []string{LocalAccountRequester}
	}
	return r.Local.Accounts
}

// ResolveLocalUsername picks the local account a local sudo request targets.
//
// policy is the role's allowed accounts, advertised is what the agent
// reported, requester is who asked, and requested is the account they picked
// ("" if none). The result is always an advertised account allowed by the
// policy. It fails, never falls back, when the pick is not allowed, when
// nothing matches, or when more than one account matches and none was picked.
func ResolveLocalUsername(policy []string, advertised []localaccounts.Account, requester *Identity, requested string) (string, error) {
	candidates := LocalAccountCandidates(policy, advertised, requester)
	requested = strings.TrimSpace(requested)

	if requested != "" {
		for _, candidate := range candidates {
			if candidate == requested {
				return requested, nil
			}
		}
		return "", fmt.Errorf("local account %q is not allowed for this role on this agent (allowed: %s)", requested, describeCandidates(candidates))
	}

	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("no local account on this agent is allowed for this role and requester")
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("pick a local account with local_username (allowed: %s)", describeCandidates(candidates))
	}
}

// LocalAccountCandidates returns the advertised accounts the policy allows
// for requester, sorted.
func LocalAccountCandidates(policy []string, advertised []localaccounts.Account, requester *Identity) []string {
	allowed := map[string]bool{}
	for _, entry := range policy {
		entry = strings.TrimSpace(entry)
		switch {
		case entry == "":
		case entry == LocalAccountAny:
			for _, account := range advertised {
				allowed[account.Username] = true
			}
		case strings.EqualFold(entry, LocalAccountRequester):
			for _, name := range requesterAccountNames(requester) {
				for _, account := range advertised {
					if strings.EqualFold(account.Username, name) {
						allowed[account.Username] = true
					}
				}
			}
		default:
			for _, account := range advertised {
				if account.Username == entry {
					allowed[account.Username] = true
				}
			}
		}
	}

	candidates := make([]string, 0, len(allowed))
	for name := range allowed {
		if localaccounts.IsDenied(name, nil) {
			continue
		}
		candidates = append(candidates, name)
	}
	sort.Strings(candidates)
	return candidates
}

func requesterAccountNames(identity *Identity) []string {
	if identity == nil || identity.User == nil {
		return nil
	}
	var names []string
	if username := strings.TrimSpace(identity.User.Username); username != "" {
		names = append(names, username)
	}
	if email := strings.TrimSpace(identity.User.Email); email != "" {
		if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
			names = append(names, local)
		}
	}
	return names
}

func describeCandidates(candidates []string) string {
	if len(candidates) == 0 {
		return "none"
	}
	return strings.Join(candidates, ", ")
}
