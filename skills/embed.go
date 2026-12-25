// Package skills 内嵌随 CLI 发布的可移植 Agent 说明。
package skills

import (
	"embed"
	"io/fs"
)

//go:embed wildtoken/SKILL.md wildtoken/references/*.md
var files embed.FS

func Files() fs.FS { return files }
