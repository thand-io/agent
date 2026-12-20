package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/thand-io/agent/internal/grants"
)

var configDeviceKeyFile string

var configDeviceKeyCmd = &cobra.Command{
	Use:   "device-key",
	Short: "Print this device's attestation public key, creating the key if needed",
	Long: `Print the public key this device signs its results with.

Add the output to the server's grants.device_keys, keyed by this agent's
system identifier (thand config device-id, unless THAND_AGENT_ID overrides
it). The server then accepts results from this agent only when they are
signed with the matching private key, which never leaves this machine.`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path := strings.TrimSpace(configDeviceKeyFile)
		if path == "" {
			path = grants.DeviceKeyPath(configuredGrants())
		}
		key, _, err := grants.LoadOrCreateDeviceKey(path)
		if err != nil {
			return err
		}
		signer, err := grants.NewSigner(key)
		if err != nil {
			return err
		}
		encoded, err := grants.EncodePublicKey(signer.PublicKey())
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), encoded)
		return err
	},
}

// configuredGrants returns the grants config from the loaded config, if any.
func configuredGrants() grants.Config {
	if cfg == nil {
		return grants.Config{}
	}
	services := cfg.GetServicesConfig()
	if services == nil {
		return grants.Config{}
	}
	temporalConfig := services.GetTemporalConfig()
	if temporalConfig == nil {
		return grants.Config{}
	}
	return temporalConfig.Grants
}

func init() {
	configDeviceKeyCmd.Flags().StringVar(&configDeviceKeyFile, "key-file", "", "device key file (default: services.temporal.grants.device_key_file, or the user config directory)")
	configCmd.AddCommand(configDeviceKeyCmd)
}
