# XinSeek for Windows

非官方 DeepSeek 桌面客户端（Windows 移植版），基于 [MyGo](https://github.com/egoist/mygo) 原生 UI + WebView 复用 DeepSeek 免费网页版，整窗 Liquid Glass 玻璃界面。不接入自有模型或付费 API，与 DeepSeek 无关联。

源自 [lengfc09/xinseek](https://github.com/lengfc09/xinseek) 的 macOS 版本（在 Mac 上功能完好），本仓库是它的 Windows 移植与修复。

## 功能

- **整窗 Liquid Glass**：页面浮在窗口玻璃（Acrylic）上，玻璃强度滑动条 0–100% 连续调节，页面底色随强度渐变透明
- **顶部拖拽条**：按住窗口顶部拖动、双击最大化/还原；页面其余区域正常交互（文字可选、按钮可点）
- **托盘**：单击弹出玻璃弹出层，双击显示主窗口，右键菜单
- **全局快捷键**：录制式录入（点方框→按下组合键即生效），触发显示/隐藏主窗口
- 设置：启动恢复会话、页面跟随系统主题、窗口置顶、玻璃强度
- 会话记忆：最近会话列表与启动恢复

## 构建

需要 Windows、Go 1.27+ 与 MyGo（`go tool mygo`）：

```bash
go tool mygo build
# 产出 build/windows-amd64/XinSeek.exe 与 xinseek-setup-<version>-amd64.exe
```

运行需要 [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)（Win11 自带）。

诊断：`XinSeek.exe` 旁的 `deepseek-debug.log`；调试环境变量 `MYGO_DEBUG_GLASS=1`（玻璃注入探针）、`MYGO_DEBUG_OPEN_SETTINGS=1`（启动自动打开设置窗）。

## Windows 移植要点（相对 macOS 版）

macOS 版的 Windows release「打开无反应」根因：`Page.Eval` 阻塞等待页面回包，而回包由主线程消息循环派发；`OnDidNavigate` 回调（主线程）里同步调用 Eval → 主线程自锁，WebView2 回调全部饿死。移植版把所有主线程可达的 Eval 改为异步 + 超时（详见 `PORT-NOTES.md`）。

其余 Windows 适配：玻璃脚本初始化自愈（WebView2 注入点更早，容错重试）、veil 透明度与 macOS 同款公式、固定顶部拖拽条替代页面启发式、托盘双击识别、应用名决定用户数据目录（改名自动迁移旧数据）。

## 免责声明

非官方客户端：复用 DeepSeek 免费网页版，不接入自有模型或付费 API。与 DeepSeek 无关联。
