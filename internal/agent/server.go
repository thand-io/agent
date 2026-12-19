package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/thand-io/agent/internal/config"
	server "github.com/thand-io/agent/internal/daemon"
)

// This file creates a local server to handle CLI requests.
// these CLI requests are primarily used to authenticate
// and authorize the user to access various resources defined
// by the roles and workflows.

func StartWebService(cfg *config.Config) (*server.Server, error) {
	// Initialize the web server with the provided configuration
	webServer := server.NewServer(cfg)

	// Start the server - this is blocking
	if err := webServer.Start(); err != nil {
		return nil, fmt.Errorf("failed to start web service: %w", err)
	}

	// Fleet management over OpAMP. A misconfiguration here is logged but
	// doesn't stop the agent: it only loses central visibility.
	opampClient, err := StartOpAMPClient(cfg)
	if err != nil {
		logrus.WithError(err).Errorln("OpAMP client not started")
	} else if opampClient != nil {
		webServer.AddStopHook(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := opampClient.Stop(ctx); err != nil {
				logrus.WithError(err).Warnln("Failed to stop the OpAMP client")
			}
		})
	}

	return webServer, nil
}
