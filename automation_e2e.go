//go:build e2e

// e2e 构建专用：启用 automation 插件，供 mygo-automation CLI 驱动与截图。
// 正式构建不带 e2e 标签，本文件不参与编译；release 构建（mygo build）
// 另带 mygo_noinspector，插件亦被裁掉。
package main

import (
	"os"

	_ "github.com/egoist/mygo/plugins/automation"
)

// MYGO_DEMO_FLYOUT=1 时启动 3 秒后自动弹出托盘面板，供 e2e 截图验证。
func init() {
	demoFlyoutOnStart = os.Getenv("MYGO_DEMO_FLYOUT") != ""
}
