package ctl

import (
	"runtime/debug"
	"strings"
)

func clientVersion() string {
	info, _ := debug.ReadBuildInfo()
	return buildVersion(Version, info)
}

// 没有用链接参数指定版本时，go install 仍会保留模块版本。
func buildVersion(override string, info *debug.BuildInfo) string {
	if override != "dev" {
		return override
	}
	if info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return override
}
