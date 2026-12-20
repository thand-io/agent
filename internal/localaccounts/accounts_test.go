package localaccounts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseDarwinKeepsOnlyHumanAccounts(t *testing.T) {
	users := `_spotlight               89
daemon                   1
nobody                   -2
root                     0
hugh                     501
guest                    201
alice                    502
`
	admins := "GroupMembership: root hugh\n"
	assert.Equal(t, []Account{
		{Username: "alice", UID: 502},
		{Username: "hugh", UID: 501, Admin: true},
	}, ParseDarwin(users, admins))
}

func TestParseLinuxKeepsOnlyHumanAccounts(t *testing.T) {
	passwd := `root:x:0:0:root:/root:/bin/bash
daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin
nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin
svc:x:1500:1500::/srv:/usr/sbin/nologin
hugh:x:1000:1000:Hugh:/home/hugh:/bin/bash
bob:x:1001:1001:Bob:/home/bob:/bin/zsh
# comment
`
	group := "sudo:x:27:hugh\nwheel:x:10:\n"
	assert.Equal(t, []Account{
		{Username: "bob", UID: 1001},
		{Username: "hugh", UID: 1000, Admin: true},
	}, ParseLinux(passwd, group))
}

func TestIsDenied(t *testing.T) {
	assert.True(t, IsDenied("ROOT", nil))
	assert.True(t, IsDenied("svc", []string{"svc"}))
	assert.False(t, IsDenied("hugh", nil))
}
