package models

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/localaccounts"
)

var advertisedAccounts = []localaccounts.Account{
	{Username: "hugh", UID: 501, Admin: true},
	{Username: "alice", UID: 502},
	{Username: "build", UID: 503},
}

func requesterIdentity(email, username string) *Identity {
	return &Identity{ID: email, User: &User{Email: email, Username: username}}
}

func TestResolveLocalUsername(t *testing.T) {
	hugh := requesterIdentity("hugh@example.com", "")
	tests := []struct {
		name      string
		policy    []string
		requester *Identity
		requested string
		want      string
		wantErr   string
	}{
		{name: "default is the requester's own account", requester: hugh, want: "hugh"},
		{name: "requester matched by username", policy: []string{"requester"}, requester: requesterIdentity("h.neale@example.com", "alice"), want: "alice"},
		{name: "requester with no matching account", policy: []string{"requester"}, requester: requesterIdentity("zoe@example.com", ""), wantErr: "no local account"},
		{name: "fixed account", policy: []string{"build"}, requester: hugh, want: "build"},
		{name: "fixed account the agent does not have", policy: []string{"ops"}, requester: hugh, wantErr: "no local account"},
		{name: "any account needs a pick", policy: []string{"*"}, requester: hugh, wantErr: "pick a local account"},
		{name: "any account, picked", policy: []string{"*"}, requester: hugh, requested: "alice", want: "alice"},
		{name: "pick outside the policy is refused", policy: []string{"requester"}, requester: hugh, requested: "alice", wantErr: "not allowed"},
		{name: "pick the agent does not have is refused", policy: []string{"*"}, requester: hugh, requested: "root", wantErr: "not allowed"},
		{name: "requester or a fixed account, picked", policy: []string{"requester", "build"}, requester: hugh, requested: "build", want: "build"},
		{name: "nil requester", policy: []string{"requester"}, wantErr: "no local account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := &Role{}
			if tt.policy != nil {
				role.Local = &RoleLocalAccess{Accounts: tt.policy}
			}
			got, err := ResolveLocalUsername(role.AllowedLocalAccounts(), advertisedAccounts, tt.requester, tt.requested)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveLocalUsernameNeverOffersDeniedAccounts(t *testing.T) {
	advertised := append([]localaccounts.Account{{Username: "root", UID: 0}}, advertisedAccounts...)
	candidates := LocalAccountCandidates([]string{"*"}, advertised, nil)
	assert.NotContains(t, candidates, "root")
}
