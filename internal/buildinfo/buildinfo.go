// Package buildinfo carries the binary's name and the version the release
// stamps into it. Java: MirrorNodeBinary.
//
// The Dockerfile sets the version with
// -ldflags "-X qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo.Version=<tag>".
package buildinfo

// Name is the binary's file name, what --version prints first and what the
// User-Agent towards qits-artifacts starts with. It is the Java daemon's name,
// not this repository's.
const Name = "qits-mirror-node"

// Version is the released tag, "dev" in a developer's build.
var Version = "dev"
