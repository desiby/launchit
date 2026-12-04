// Package version holds build metadata and the agent/server compatibility rule.
package version

import "strings"

// Version is overridden at build time with -ldflags "-X .../version.Version=v0.x.y".
var Version = "v0.1.0"

// Compatible reports whether an agent version may join this control plane:
// same major.minor series (patch releases are interchangeable). This lets an
// upgrade roll the control plane first and then nodes one at a time.
func Compatible(agent string) bool {
	return series(agent) == series(Version)
}

func series(v string) string {
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(parts) < 2 {
		return v
	}
	return parts[0] + "." + parts[1]
}
