// Package upgrade implements the central APIS Agent remote upgrade state
// machine, pre-flight policy & Relay downstream safety checks, canceling race
// convergence, startup orphan recovery, and 210s post-restart timeout sweeping.
package upgrade
