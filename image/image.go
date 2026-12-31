// Package image embeds the build context of the den image.
package image

import "embed"

//go:embed Dockerfile daemon.json agent.md
var Files embed.FS
