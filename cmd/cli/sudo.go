package cli

import (
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
	"github.com/thand-io/agent/internal/common"
	"github.com/thand-io/agent/internal/models"
)

var sudoCmd = &cobra.Command{
	Use:     "sudo [command...]",
	Short:   "Request local sudo access or run a privileged command",
	Long:    `Request time-bound local sudo access or run a single privileged command through the local provider.`,
	PreRunE: preRunClientConfigWithSessionE,
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
		duration, _ := cmd.Flags().GetString("duration")
		device, _ := cmd.Flags().GetString("device")
		if !cmd.Flags().Changed("device") {
			device = common.GetDeviceID().String()
		}
		request, err := buildLocalSudoElevationRequest(args, reason, duration, device)
		if err != nil {
			return err
		}
		if localUser, _ := cmd.Flags().GetString("user"); localUser != "" {
			// A pick only: the server checks it against the role's
			// local.accounts and the accounts this agent advertises.
			request.Metadata["local_username"] = localUser
		}

		return MakeElevationRequest(request)
	},
}

func buildLocalSudoElevationRequest(args []string, reason, duration, device string) (*models.ElevateRequest, error) {
	return buildLocalSudoElevationRequestForOS(runtime.GOOS, args, reason, duration, device)
}

func buildLocalSudoElevationRequestForOS(goos string, args []string, reason, duration, device string) (*models.ElevateRequest, error) {
	if len(reason) == 0 {
		return nil, fmt.Errorf("--reason is required")
	}
	if cfg == nil {
		return nil, fmt.Errorf("configuration is not loaded")
	}

	metadata := models.LocalSudoRequestMetadata{
		Mode: models.LocalSudoModeTimed,
	}

	if len(args) > 0 {
		if goos == "darwin" {
			return nil, fmt.Errorf("privileged command mode is not supported on macOS in broker v1; request timed sudo access instead")
		}
		metadata.Mode = models.LocalSudoModeCommand
		metadata.Command = append([]string(nil), args...)
	}

	role, err := cfg.GetRoleByName(models.LocalSudoRoleIdentifier)
	if err != nil {
		return nil, fmt.Errorf("local sudo role %q is not configured: %w", models.LocalSudoRoleIdentifier, err)
	}

	request := &models.ElevateRequest{
		Role:     models.CloneRole(role),
		Device:   device,
		Reason:   reason,
		Duration: duration,
		Metadata: metadata.AsMap(),
	}
	if err := models.NormalizeLocalSudoRequest(request, cfg.GetProviders().Definitions); err != nil {
		return nil, err
	}

	return request, nil
}

func init() {
	requestCmd.AddCommand(sudoCmd)

	sudoCmd.Flags().StringP("duration", "d", "", "Duration of timed sudo access (for example 30m or 1h)")
	sudoCmd.Flags().StringP("reason", "e", "", "Reason for the sudo request")
	sudoCmd.Flags().String("device", "", "Canonical device_id for local sudo execution (defaults to the current device when omitted)")
	sudoCmd.Flags().String("user", "", "Local account to elevate, when the role allows more than one (defaults to your own account)")
}
