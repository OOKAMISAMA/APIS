// Package updater implements the zero-trust atomic self-updater, startup
// environment probe, pre-download offline trust-chain verifier, streaming
// downloader, and post-restart health watchdog with anti-loop rollback for
// apis-agent.
//
// Security invariants:
//   - Zero CGO and zero third-party dependencies (Go standard library only).
//   - Pre-download offline verification (SHA256SUMS.sig -> agent-manifest.json
//     -> version/os/arch/size/sha256) rejects forged or downgraded upgrades
//     before issuing any HTTP download request.
//   - Temporary and backup binaries (.tmp/.bak) stay in binDir for same-FS
//     atomic os.Rename(2); state and rollback JSON files stay in stateDir (0600).
//   - Non-root hardened sandboxes (ProtectSystem=full) are never weakened;
//     startup probing reports binary_dir_not_writable accurately.
package updater
