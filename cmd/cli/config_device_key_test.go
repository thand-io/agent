package cli

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/thand-io/agent/internal/grants"
)

func TestConfigDeviceKeyCommandPrintsAStablePublicKey(t *testing.T) {
	configDeviceKeyFile = filepath.Join(t.TempDir(), "device-key.pem")
	t.Cleanup(func() { configDeviceKeyFile = "" })

	run := func() string {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := configDeviceKeyCmd.RunE(cmd, nil); err != nil {
			t.Fatalf("RunE returned error: %v", err)
		}
		return out.String()
	}

	first := run()
	if _, err := grants.ParsePublicKey(first); err != nil {
		t.Fatalf("output is not a public key: %v\n%s", err, first)
	}
	if second := run(); second != first {
		t.Fatalf("device key changed between runs:\n%s\n%s", first, second)
	}
}
