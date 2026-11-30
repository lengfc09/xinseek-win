# xinseek Windows 移植 — 移植说明（PORT-NOTES）

来源：github.com/lengfc09/xinseek @ fe41078（macOS 版功能完好，Windows release 打开无反应）。
本目录为独立移植项目，与上游的差异全部集中在 `main.go`。

## 根因（已双向实锤）

**`mygo.Page.Eval` 阻塞到页面回包，而回包由主线程消息循环派发；上游在
`OnDidNavigate` 回调（主线程）里同步调用 Eval（injectGlass 注入玻璃脚本），
主线程在等一个只有它自己能派发的回包 → 启动约 1 秒即自锁。** 此后
WebView2 的一切回调饿死：脚本注入不进、标题事件不触发、页面永远"未就绪"，
15 秒后只剩"页面未能显示"诊断面板——即用户看到的"打开没有任何反应"。

macOS 后端（WKWebView）回调派发路径不同，同样的代码在 Mac 一直正常。

证据（本机 Windows 11 / RDP / WebView2 158.0.4370.45）：
- 减法二分：仅移除 OnDidNavigate 里的 Eval，其余全部保持失败配置 → 一切恢复；
- 20 行最小复现：仅在 OnDidNavigate 里加一个同步 Eval → 稳定复现全冻结
  （`mygo-desktop` 技能 scripts/eval_deadlock_repro.md 有完整复现代码）；
- 旁证：CDP 能连上页面但 Runtime.evaluate 无应答（主线程停摆后合成/回调全断）。

## 修改清单（全部在 main.go）

1. 新增 `evalAsync(page, code, done)`：goroutine + `EvalContext` 5 秒超时。
   所有可能落在主线程的 Eval 一律改走它：
   - `injectGlass`（OnDidNavigate 内调用——**致命点**）
   - `newConversation`（菜单/托盘/弹层按钮）
   - `toggleSider`（菜单）
   - `applyGlass`（设置窗口滑条，渲染回调内）
2. 本来就在 goroutine 里的 Eval（3 秒轮询、4s/10s 探针、15 秒诊断）改为
   `EvalContext` 带超时，杜绝永久等待的 goroutine 泄漏。
3. glassScript 自愈加固：
   - 整体 try/catch；失败时记录 `window.__mygoGlassErr` 并**撤掉幂等守卫**，
     让后续注入（导航/50ms~5s 定时补发）自动重试。旧版守卫先置位、脚本中途
     崩一次就永久失效（实测崩溃点：document-created 阶段 `appendChild` 到
     null 的宿主节点，WebView2 注入点比 WKWebView 更早）；
   - `<style>` 挂载改为防御性（head/documentElement 未就绪时等 DOMContentLoaded）；
   - 初始化完整走完后清空 `__mygoGlassErr`；
   - Windows 诊断探针 JSON 增加 `gerr` 字段。

macOS 行为不受影响（同一套代码，仅 Eval 调用形态变化）。

## 验证记录（2026-11-30，本机 Windows 11 RDP 会话）

- `go tool mygo build` → `build/windows-amd64/DeepSeek.exe` + NSIS 安装包 ✓
- 启动后 PROBE[4s]/[10s] 秒回，页面完整加载（chat.deepseek.com 登录页）✓
- 窗口标题随页面标题同步（"DeepSeek - Into the Unknown"）✓
- 玻璃脚本：faded>0、veil 就位、`gerr:""` ✓；玻璃强度滑条实时生效
  （元素 alpha 0.5→0.15 连续变化，采样值实测）✓
- WebView 截图（deepseek-screen-*.png）：登录页完整渲染 ✓
- 托盘/弹层/设置窗口的外观点检未做自动化（自动化抓屏期间用户正在操作机器，
  屏幕层不可控），建议实机点一遍。

## 2026-11-30 晚二轮：4 个 bug / 建议（Ben 实测反馈）

1. **全窗口可拖、页面文字选不了** —— 根因：拖拽走页面 `--app-region: drag`
   （mygo bridge 在 mousedown 查该 CSS 变量），而它是**继承属性**；旧 markDrag
   启发式在 DeepSeek 页面匹到整页包装容器，drag 灌满全页。修复：弃用页面
   启发式，注入固定顶部拖拽条（34px，`#__mygo-dragbar`）：顶部任意处拖动/
   双击最大化，悬停到下方按钮自动 `pointer-events:none` 让位给点击；页面
   其余区域默认 `--app-region: no-drag`。验收：页面区拖动窗口 Δ(0,0)、
   顶部条拖动 Δ(260,20) 精确跟随，PROBE `drg:true`。
2. **托盘双击没反应** —— Windows 托盘每次点击都发 OnClick（双击发两次），
   无独立双击事件。修复：OnClick 内 450ms 间隔识别双击 → 显示主窗口
   （关掉 flyout）；单击维持弹出 flyout；回调统一 `mygo.RunOnMain` 切主线程。
   （合成点击托盘不稳，双击手势请实机点一次确认。）
3. **改名 XinSeek** —— mygo.json name、appTitle、设置页 About、设置窗口标题、
   托盘 tooltip/菜单全部改名；产物 XinSeek.exe + xinseek-setup-0.2.0-amd64.exe。
   注意：应用名决定 PathUserData，改名会让 `%APPDATA%\<name>` 换目录——
   已加 `migrateOldState` 自动迁移旧 `DeepSeek` 目录的设置/最近会话
   （登录态在 WebView2 目录不受影响）。identifier 未动（保持兼容）。
4. **全局快捷键设置入口** —— 设置页新增「全局快捷键」行：**录制式**输入
   （点方框→按下组合键即录入并注册，Esc 取消、Backspace 清除；无修饰键
   的普通键拒绝录入防抢键，F1–F12 例外）。HandleInput 拿原始按键流翻译成
   accelerator 串（规范序 Super/Ctrl/Alt/Shift），mygo.GlobalShortcut 注册，
   触发=显示/隐藏主窗口。实测（Ben 实机 + 合成输入）：录制 K → 触发 ×7 →
   改录 L → 触发 → 换回 K，日志「已注册/触发」全对上；合成输入预置
   Ctrl+Alt+D 端到端 True→False→True 切换通过。
   顺带：设置窗加高到 560、所有描述文本 .Wrap() 防裁切；新增
   `MYGO_DEBUG_OPEN_SETTINGS=1` 调试钩子（3 秒后自动开设置窗供截图）。

窗口状态（位置/尺寸）也随改名落到 `%APPDATA%\XinSeek\` 新目录，测试期被写
坏的 720×700 旧状态自动作废，默认 1180×760。

## 遗留 / 可选

- ~~Windows 玻璃外观~~ **已修**（2026-11-30 晚）：glassScript 的 veil 透明度原在
  Windows 分支钉死 `'1'`（垫底实心，Acrylic 永远透不出，玻璃形同虚设）。已改为
  与 macOS 同款 `0.9×(1−强度)`：0% 近原版实心，100% 全玻璃。实测 veilOp
  严格跟随（0.27→0.656 / 0.5→0.45 / 0.85→0.135），元素渐变 96 项生效。
- 窗口状态文件 `%APPDATA%\DeepSeek\window-state.json` 与旧版共享，测试期被
  写成 720×700@(0,0)，删掉该文件即恢复默认 1180×760。
- 未做代码签名（signtool 未安装）；发布渠道、更新密钥属发布流程，不在本次范围。
- 本目录与 `xinseek-win\` 根目录下另一份构建产物（并行会话产出）互不覆盖；
  进程名 DeepSeek.exe 在测试期会被并行会话的 `taskkill /IM DeepSeek.exe` 波及，
  测试时可复制改名运行。
