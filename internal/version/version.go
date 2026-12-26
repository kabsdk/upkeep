// Package version holds the version every Upkeep program reports. The build sets it:
//
//	go build -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=0.1.0"
package version

// Version is "dev" in a build that did not set it.
var Version = "dev"
