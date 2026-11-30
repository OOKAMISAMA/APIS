// Package scripts embeds production helper scripts served by apis-server.
package scripts

import _ "embed"

// InstallAgentScript is the production Linux Agent one-click install / uninstall script.
//
//go:embed install-agent.sh
var InstallAgentScript []byte
