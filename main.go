// XinSeek — 非官方 DeepSeek 桌面客户端（macOS/Windows），MyGo 原生 UI。
//
// 架构（参考 https://mygo.run/zh/docs）：
//   - 原生 UI 窗口（mygo.WindowOptions.Content: ui.View），由 Metal 绘制；
//   - 窗口内容区是一个 WebView（Window.NewWebView，系统 WKWebView），
//     加载并复用 DeepSeek 免费网页版，不接入自有模型或付费 API；
//   - 主窗口整块 Liquid Glass：Transparent + VibrancyGlass，网页底色由
//     注入 CSS 打透明，DeepSeek 内容浮在整块玻璃上；无自绘标题栏、
//     无红绿灯（HideWindowButtons），纯内容窗口；拖拽走页面顶栏
//     （--app-region: drag，区内按钮保持可点击）；
//   - 托盘左键弹出玻璃弹出层（NewFlyout + NSPopover）：最近会话与快捷入口；
//     右键弹出菜单；
//   - 设置窗口（VibrancySidebar 材质）：启动恢复、页面跟随系统主题、窗口置顶；
//   - 快捷键（应用菜单注册）：⌘N 新对话、⌘B 切换网页侧栏、⌘W 关闭窗口、
//     ⌘R 重新载入、⌘[ / ⌘] 前进后退、⌘, 设置、⌘T 置顶。⌘N/⌘B 通过注入 JS
//     驱动 DeepSeek 自己的按钮（选择器经真实登录态页面探测确认：按图标
//     SVG 路径与按钮文案匹配，两态通用），找不到时回退为页面导航。
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed tray-icon.png
var trayIconPNG []byte

const (
	appTitle    = "XinSeek"
	appVersion  = "0.2.0"
	deepseekURL = "https://chat.deepseek.com/"
	titleBarH   = 34 // inset 标题栏高度（紧凑）
	maxRecent   = 8  // 最近会话条数上限
)

// userAgent 在 macOS 用 Safari 标识，使 DeepSeek 网页版按桌面浏览器的方式
// 工作；Windows 的 WebView2 是 Chromium 内核，冒充 Safari 有渲染风险，
// 用 Chrome 桌面标识。
const (
	userAgentMac = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
		"AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15"
	userAgentWin = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

func pageUserAgent() string {
	if runtime.GOOS == "windows" {
		return userAgentWin
	}
	return userAgentMac
}

// themeFixScript 在页面脚本前把 DeepSeek 的主题偏好（localStorage 的
// __appKit_<id>_themePreference）强制为 system，使页面跟随系统深浅色。
// 「页面跟随系统主题」设置关闭时不注入。
const themeFixScript = `(function () {
  try {
    Object.keys(localStorage).forEach(function (k) {
      if (k.indexOf('_themePreference') !== -1) {
        localStorage.setItem(k, 'system');
      }
    });
  } catch (e) {}
})()`

// glassScript 让 DeepSeek 页面浮在窗口玻璃上：所有底色（页面背景、
// 结构容器、输入框、按钮胶囊、聊天气泡等一切元素）按（1 - 玻璃强度）
// 统一渐变不透明度——0% 为原版实心外观，100% 全透明，中间连续过渡；
// 窗口玻璃的模糊从半透明底色里透出，整页呈磨砂玻璃感。
//
// SPA 重绘由 MutationObserver 与定时扫描兜底。
const glassScript = `(function () {
  if (window.__mygoGlassOn) return; // 幂等：重复注入不叠加
  window.__mygoGlassOn = 1;
  try {
  var stats = window.__mygoGlassStats = {faded: 0};
  // 玻璃强度 0~1：0 = 原版实心外观（恢复页面原色），1 = 全玻璃。
  var strength = (typeof window.__mygoGlassInit === 'number') ? window.__mygoGlassInit : 0.5;
  var touched = [];
  function parseRGBA(c) {
    var m = /rgba?\(([^)]+)\)/.exec(c || '');
    if (!m) return null;
    var p = m[1].split(',').map(function (s) { return parseFloat(s); });
    return [p[0], p[1], p[2], p.length > 3 ? p[3] : 1];
  }
  // parseHex 解析 #rgb / #rgba / #rrggbb / #rrggbbaa（渐变色标常用）。
  function parseHex(h) {
    h = h.slice(1);
    if (h.length === 3 || h.length === 4) {
      h = h.replace(/./g, function (c) { return c + c; });
    }
    if (h.length !== 6 && h.length !== 8) return null;
    var a = h.length === 8 ? parseInt(h.slice(6, 8), 16) / 255 : 1;
    return [parseInt(h.slice(0, 2), 16), parseInt(h.slice(2, 4), 16), parseInt(h.slice(4, 6), 16), a];
  }
  // fadeImage 把渐变背景图里的每个色值乘以 k，得到连续渐变的背景图；
  // 含 url(图片) 的无法按色渐变，返回 null（调用方清掉，同原行为）。
  function fadeImage(img, k) {
    if (!img || img === 'none') return null;
    if (img.indexOf('url(') !== -1) return null;
    return img.replace(/rgba?\([^)]+\)|#[0-9a-fA-F]{3,8}\b/g, function (m) {
      var c = m.charAt(0) === '#' ? parseHex(m) : parseRGBA(m);
      if (!c) return m;
      return 'rgba(' + c[0] + ',' + c[1] + ',' + c[2] + ',' + (c[3] * k).toFixed(3) + ')';
    });
  }
  function touch(el) {
    if (!el.__mygoTouched) {
      el.__mygoTouched = true;
      el.__mygoBgInline = el.style.backgroundColor;
      el.__mygoImgInline = el.style.backgroundImage;
      touched.push(el);
    }
  }
  function restore(el) {
    if (!el.__mygoTouched) return;
    el.__mygoTouched = false;
    if (el.__mygoStatW) {
      stats.wsum -= el.__mygoStatW;
      stats.rsum -= el.__mygoStatR;
      stats.gsum -= el.__mygoStatG;
      stats.bsum -= el.__mygoStatB;
      el.__mygoStatW = 0;
    }
    el.style.removeProperty('transition');
    if (el.__mygoBgInline) el.style.setProperty('background-color', el.__mygoBgInline);
    else el.style.removeProperty('background-color');
    if (el.__mygoImgInline) el.style.setProperty('background-image', el.__mygoImgInline);
    else el.style.removeProperty('background-image');
  }
  // 伪元素背景（气泡遮罩等，占主界面观感的大头）写不了内联样式：
  // 按颜色生成样式表规则（data 属性选择器），alpha 同样按（1-强度）
  // 连续渐变。每轮先撤掉规则再读伪元素真实色，避免旧色自我固化。
  var pseudoStyle = document.createElement('style');
  // 防御性挂载：文档创建早期 head/documentElement 可能尚未就绪（WebView2
  // 的 document-created 注入点），直接 appendChild 会抛错并中断整个初始化。
  var styleHost = document.head || document.documentElement;
  if (styleHost) styleHost.appendChild(pseudoStyle);
  else document.addEventListener('DOMContentLoaded', function () {
    (document.head || document.documentElement).appendChild(pseudoStyle);
  });
  var pseudoB = {}, pseudoA = {}; // 色值 -> {i, c}
  function pseudoId(map, colorStr) {
    var c = parseRGBA(colorStr);
    if (!c) return -1;
    var key = c.join(',');
    if (!map[key]) map[key] = {i: Object.keys(map).length, c: c};
    return map[key].i;
  }
  function rebuildPseudo() {
    // 遮罩条宿主的伪元素底一并清零（data-mygo-pc 标记）；伪元素背景图
    // （渐变）整层按（1-强度）透明度渐变（data-mygo-pi 标记）。
    var rules = ['[data-mygo-pc]::before, [data-mygo-pc]::after {' +
      ' background-color: transparent !important; }'];
    var k = 1 - strength;
    if (k < 1) {
      rules.push('[data-mygo-pi]::before, [data-mygo-pi]::after {' +
        ' opacity: ' + k.toFixed(3) + ' !important; }');
    }
    for (var key in pseudoB) {
      var e = pseudoB[key], c = e.c;
      rules.push('[data-mygo-pb="' + e.i + '"]::before { background-color: rgba(' +
        c[0] + ',' + c[1] + ',' + c[2] + ',' + (c[3] * k).toFixed(3) + ') !important; }');
    }
    for (var key in pseudoA) {
      var e = pseudoA[key], c = e.c;
      rules.push('[data-mygo-pa="' + e.i + '"]::after { background-color: rgba(' +
        c[0] + ',' + c[1] + ',' + c[2] + ',' + (c[3] * k).toFixed(3) + ') !important; }');
    }
    pseudoStyle.textContent = rules.join('\n');
    pseudoStyle.disabled = strength <= 0;
  }
  // setBg 写背景并记住值：值没变就不写——每次写入都是一次样式失效，
  // 是常驻 CPU 的主要来源之一。
  function setBg(el, val) {
    if (el.__mygoBgLast === val) return;
    el.__mygoBgLast = val;
    wrote(el);
    el.style.setProperty('background-color', val, 'important');
  }
  // 我们自己写样式会触发 MutationObserver 的 style 变更回调，处理不当会
  // 自我反馈成死循环。写入的元素先打标记；观察器回调是微任务，会在
  // setTimeout 清除标记之前执行，据此识别并跳过自家写入。
  var writingEls = [];
  function wrote(el) {
    if (!el.__mygoWriting) {
      el.__mygoWriting = true;
      writingEls.push(el);
    }
  }
  function clearWriting() {
    if (!writingEls.length) return;
    var els = writingEls;
    writingEls = [];
    setTimeout(function () {
      for (var i = 0; i < els.length; i++) els[i].__mygoWriting = false;
    }, 0);
  }
  // updateVeil 重写磨砂底的颜色/透明度（值没变不写）。
  function updateVeil() {
    var veil = document.__mygoGlassVeil;
    if (!veil) return;
    var w = stats.wsum || 0;
    if (w > 0) {
      var col = 'rgb(' + Math.round(stats.rsum / w) + ',' +
        Math.round(stats.gsum / w) + ',' + Math.round(stats.bsum / w) + ')';
      if (veil.__mygoCol !== col) {
        veil.__mygoCol = col;
        veil.style.backgroundColor = col;
      }
    }
    // 与 macOS 同款：0% 近原版实心（0.9），100% 全玻璃（0）。此前 Windows
    // 分支把透明度钉死 '1'（垫底实心），Acrylic/桌面永远透不出来，玻璃形同虚设。
    var op = strength <= 0 ? '0' : (0.9 * (1 - strength)).toFixed(3);
    if (veil.__mygoOp !== op) {
      veil.__mygoOp = op;
      veil.style.opacity = op;
    }
  }
  // fade 把元素底色按（1 - 强度）渐变。每轮先撤掉上一次的内联覆盖、
  // 重新读主题的真实底色再渐变——否则系统主题切换后，getComputedStyle
  // 读回的是我们自己写入的旧颜色并自我固化，背景永远停在旧主题。
  // alpha 是【原 alpha × (1-强度)】：DeepSeek 的 hover/吸顶条常用
  // rgba(0,0,0,0.0x) 微透明遮罩，直接把 alpha 换成 0.6 会把浅遮罩
  // 放大成大黑块。
  // 「条状物」（高≤64px 且宽≥45% 屏宽）与 sticky/fixed 同属遮罩，
  // 强度>0 时直接清零：它们的实底按比例渐变后仍是一条硬边深色带。
  function fade(el, r, forceClear) {
    var k = 1 - strength;
    // 页面自己的行内样式（React inline style）会被我们的 setProperty 覆盖，
    // 必须缓存并在每轮恢复后再读真实底色——直接 removeProperty 会把行内
    // 原值永久抹掉，导致这些元素任何强度都透明（只有 0 恢复）。优先级
    // important 是我们写的标记；页面重写行内样式时不带 important，借此
    // 刷新缓存（主题切换后行内背景保持新鲜）。
    var ours = el.style.getPropertyPriority('background-color') === 'important';
    var inlineNow = el.style.getPropertyValue('background-color');
    var imgOurs = el.style.getPropertyPriority('background-image') === 'important';
    var imgNow = el.style.getPropertyValue('background-image');
    touch(el);
    if (!ours && inlineNow) el.__mygoBgInline = inlineNow;
    if (!imgOurs && imgNow) el.__mygoImgInline = imgNow;
    // 禁掉该元素的颜色过渡：主题切换/扫描改色必须瞬时到位，
    // 否则每轮改色都触发页面自带的 300ms 渐变，呈现"一步一步"变色。
    if (!el.__mygoTransSet) {
      el.__mygoTransSet = true;
      wrote(el);
      el.style.setProperty('transition', 'none', 'important');
    }
    if (ours) {
      wrote(el);
      if (el.__mygoBgInline) el.style.setProperty('background-color', el.__mygoBgInline);
      else el.style.removeProperty('background-color');
    }
    if (imgOurs) {
      wrote(el);
      if (el.__mygoImgInline) el.style.setProperty('background-image', el.__mygoImgInline);
      else el.style.removeProperty('background-image');
    }
    var cs = getComputedStyle(el);
    var rgba = parseRGBA(cs.backgroundColor);
    var bar = r.height <= 64 && r.width >= 0.45 * window.innerWidth;
    var chrome = bar || cs.position === 'sticky' || forceClear;
    // 原色缓存：拖滑条时按它直接重写，不再做 getComputedStyle。
    el.__mygoOrig = rgba;
    el.__mygoChrome = chrome;
    el.__mygoHasImg = !!(cs.backgroundImage && cs.backgroundImage !== 'none');
    el.__mygoBgLast = ''; // 刚撤回内联覆盖，强制重写一次
    el.__mygoImgLast = '';
    if (rgba) {
      var a = chrome ? 0 : rgba[3] * k;
      // 磨砂底取色：面积加权「真表面」（alpha≥0.8，半透明遮罩不参与）。
      // 增量维护：重刷先减去旧贡献再加新贡献——增量补玻璃/拖滑条都无需
      // 全量重算，均值始终正确；旧版靠周期全扫重算，扫描一停就断档。
      if (el.__mygoStatW) {
        stats.wsum -= el.__mygoStatW;
        stats.rsum -= el.__mygoStatR;
        stats.gsum -= el.__mygoStatG;
        stats.bsum -= el.__mygoStatB;
        el.__mygoStatW = 0;
      }
      if (!chrome && rgba[3] >= 0.8) {
        var area = r.width * r.height;
        el.__mygoStatW = area;
        el.__mygoStatR = rgba[0] * area;
        el.__mygoStatG = rgba[1] * area;
        el.__mygoStatB = rgba[2] * area;
        stats.wsum += area;
        stats.rsum += el.__mygoStatR;
        stats.gsum += el.__mygoStatG;
        stats.bsum += el.__mygoStatB;
      }
      setBg(el, 'rgba(' + rgba[0] + ',' + rgba[1] + ',' + rgba[2] + ',' +
        a.toFixed(3) + ')');
      stats.faded++;
    } else if (k <= 0.001) {
      setBg(el, 'transparent');
    }
    // 背景图（装饰性渐变/图片）在玻璃上一律隐藏：页面渐变与桌面壁纸
    // 两层渐变叠在一起很丑；滑动条的中间态由纯色背景的连续渐变承担。
    if (cs.backgroundImage && cs.backgroundImage !== 'none') {
      el.__mygoImgLast = 'none';
      wrote(el);
      el.style.setProperty('background-image', 'none', 'important');
    }
  }
  function sweep() {
    if (strength <= 0) {
      // 强度 0：恢复原版外观（撤销所有内联改动，页面自绘原色）。
      for (var i = 0; i < touched.length; i++) restore(touched[i]);
      touched = [];
      stats.faded = 0;
      rebuildPseudo();
      return;
    }
    // 全量重建磨砂底取色：清空统计与各元素旧贡献，随后 fade 逐个加回。
    stats.wsum = 0;
    stats.rsum = 0;
    stats.gsum = 0;
    stats.bsum = 0;
    for (var si = 0; si < touched.length; si++) touched[si].__mygoStatW = 0;
    pseudoStyle.textContent = ''; // 撤掉规则，读到伪元素的主题真实色
    var els = document.querySelectorAll('html, body, body *');
    for (var i = 0; i < els.length; i++) {
      try {
        var el = els[i];
        if (el === document.__mygoGlassVeil) continue; // 自家层不参与渐变
        var r = el.getBoundingClientRect();
        if (r.width === 0 && r.height === 0) continue;
        var cs = getComputedStyle(el);
        // 右缘定位浮层（多轮对话的定位轨/位置标签）：贴右缘的 fixed/absolute
        // 容器整棵子树清零（标签/刻度多为 relative/static 后代）。
        // 含按钮的子树（回到底部按钮等）不属于此类，保留。
        var overlay = (cs.position === 'fixed' || cs.position === 'absolute') &&
          r.right >= window.innerWidth - 340 &&
          r.left >= window.innerWidth - 400 && r.width <= 320 &&
          el.tagName !== 'BUTTON' && el.getAttribute('role') !== 'button' &&
          !/(^|\s)ds-button/.test(el.className || '') &&
          !el.querySelector('.ds-button, button, [role="button"]');
        if (overlay) el.setAttribute('data-mygo-po', '');
        // 浮层子树内的元素（含 relative/static 后代）也按遮罩清零：我们
        // 写入的内联 !important 会压过样式表清零规则，必须在内联层解决。
        var inOverlay = overlay || !!el.closest('[data-mygo-po]');
        // 遮罩条（高≤64px 且宽≥45% 屏宽、sticky）的伪元素底统一清零，
        // 不走连续渐变——渐变出来仍是一条灰块。
        var isChrome = inOverlay || (r.height <= 64 && r.width >= 0.45 * window.innerWidth) ||
          cs.position === 'sticky';
        // 伪元素背景：登记颜色、打 data 标记，规则在末尾统一生成。
        var pb = getComputedStyle(el, '::before');
        var pbPainted = pb.content && pb.content !== 'none' && pb.backgroundColor &&
          pb.backgroundColor !== 'rgba(0, 0, 0, 0)';
        var pbImg = pb.content && pb.content !== 'none' && pb.backgroundImage &&
          pb.backgroundImage !== 'none';
        var pa = getComputedStyle(el, '::after');
        var paPainted = pa.content && pa.content !== 'none' && pa.backgroundColor &&
          pa.backgroundColor !== 'rgba(0, 0, 0, 0)';
        var paImg = pa.content && pa.content !== 'none' && pa.backgroundImage &&
          pa.backgroundImage !== 'none';
        if (isChrome) {
          if (pbPainted || paPainted) el.setAttribute('data-mygo-pc', '');
        } else {
          if (pbPainted) {
            var ib = pseudoId(pseudoB, pb.backgroundColor);
            if (ib >= 0) el.setAttribute('data-mygo-pb', ib);
          }
          if (paPainted) {
            var ia = pseudoId(pseudoA, pa.backgroundColor);
            if (ia >= 0) el.setAttribute('data-mygo-pa', ia);
          }
        }
        // 伪元素里的「真表面」（如气泡遮罩）也计入磨砂底取色。
        for (var pi = 0; pi < 2; pi++) {
          var pc = parseRGBA(pi ? pa.backgroundColor : pb.backgroundColor);
          if (pc && pc[3] >= 0.8) {
            var pArea = r.width * r.height;
            stats.wsum += pArea;
            stats.rsum += pc[0] * pArea;
            stats.gsum += pc[1] * pArea;
            stats.bsum += pc[2] * pArea;
          }
        }
        // 伪元素背景图（渐变）：整层按强度透明度渐变。
        if (pbImg || paImg) el.setAttribute('data-mygo-pi', '');
        var painted =
          (cs.backgroundColor && cs.backgroundColor !== 'rgba(0, 0, 0, 0)') ||
          (cs.backgroundImage && cs.backgroundImage !== 'none');
        if (!painted) continue;
        fade(el, r, inOverlay);
      } catch (e) {
        if (!stats.err) stats.err = String(e);
      }
    }
    clearWriting();
    rebuildPseudo();
  }
  // dragStrip 在窗口顶部铺一条固定拖拽条（与 TitleBarHeight 同高）：
  // 按住顶部任意位置拖动窗口、双击最大化/还原，其余区域完全是正常页面
  // （文字可选、按钮可点）。比旧版 markDrag 的页面启发式可靠——后者在
  // 不同页面结构下时而匹到整页包装容器（全窗口都在拖），时而匹不到。
  // bridge 只对命中目标为 --app-region:drag 的元素起拖；条子默认拦截
  // 鼠标，悬停到下方可点元素时临时 pointer-events:none 让位给点击。
  var INTERACTIVE_SEL = 'input,textarea,select,button,a[href],summary,label,' +
    '[contenteditable]:not([contenteditable="false"]),video[controls],' +
    'audio[controls],[role="button"],[role="tab"],[role="menuitem"],' +
    '[role="link"],[role="checkbox"],[role="switch"],[onclick],.ds-button';
  function dragStrip() {
    if (document.__mygoDragStrip) return;
    var host = document.head || document.documentElement;
    if (!document.body || !host) return;
    var strip = document.createElement('div');
    strip.id = '__mygo-dragbar';
    strip.setAttribute('aria-hidden', 'true');
    strip.style.cssText = 'position: fixed; top: 0; left: 0; right: 0;' +
      ' height: 34px; z-index: 2147483646; --app-region: drag;' +
      ' pointer-events: auto; cursor: default;';
    document.body.appendChild(strip);
    document.__mygoDragStrip = strip;
    // 悬停时探测条子下方的元素：是可点元素就让位（条子不吃鼠标），
    // 否则拦下做拖拽区。探测瞬间临时关闭 pointer-events，
    // elementFromPoint 才能看到条子底下的真实元素。
    document.addEventListener('mousemove', function (e) {
      if (!strip.isConnected) return;
      if (e.clientY >= 34) {
        strip.style.pointerEvents = 'none';
        return;
      }
      strip.style.pointerEvents = 'none';
      var under = null;
      try { under = document.elementFromPoint(e.clientX, e.clientY); } catch (err) {}
      var inter = under && under.closest && under.closest(INTERACTIVE_SEL);
      strip.style.pointerEvents = inter ? 'none' : 'auto';
    }, true);
  }
  function run() {
    try {
      if (!document.__mygoGlassStyled) {
        document.__mygoGlassStyled = true;
        var s = document.createElement('style');
        s.textContent = 'html::before, html::after,' +
          ' body::before, body::after { background: transparent !important;' +
          ' background-image: none !important; }' +
          // 主题切换收敛期间禁掉一切过渡，颜色瞬时到位（平时不影响动画）。
          ' html.__mygo-retheme *, html.__mygo-retheme *::before,' +
          ' html.__mygo-retheme *::after { transition: none !important; }' +
          // 右缘定位浮层（多轮对话的定位轨/位置标签）整棵子树清零：
          // 玻璃上它们是挡视线的实心块；按钮类不受影响。
          ' [data-mygo-po], [data-mygo-po] * { background-color: transparent' +
          ' !important; background-image: none !important; box-shadow: none' +
          ' !important; }' +
          ' [data-mygo-po]::before, [data-mygo-po]::after,' +
          ' [data-mygo-po] *::before, [data-mygo-po] *::after {' +
          ' background: transparent !important; box-shadow: none !important; }' +
          // 滚动条轨道/角落清零，滑块给半透明，去掉白条痕迹。
          ' ::-webkit-scrollbar, ::-webkit-scrollbar-track,' +
          ' ::-webkit-scrollbar-corner { background: transparent !important; }' +
          ' ::-webkit-scrollbar-thumb { background: rgba(128, 128, 128, 0.35)' +
          ' !important; border-radius: 4px; }' +
          // 拖拽默认全关：--app-region 是继承属性，任何祖先被标 drag
          // 都会拖垮整页；只有 markDrag 认定的顶栏条覆盖为 drag。
          ' html { --app-region: no-drag; }' +
          // 顶栏条里的可点元素保持可点：div 按钮类不在 bridge 的
          // INTERACTIVE 白名单（input/button/a…）里，不豁免会被拖拽吞掉。
          ' [role="button"], [role="tab"], [role="menuitem"], [role="link"],' +
          ' [role="checkbox"], [role="switch"], [role="option"], [onclick],' +
          ' .ds-button { --app-region: no-drag !important; }';
        (document.head || document.documentElement).appendChild(s);
        document.__mygoGlassStyle = s;
      }
      if (document.__mygoGlassStyle) {
        document.__mygoGlassStyle.disabled = strength <= 0;
      }
      // 磨砂底：替代 DeepSeek 自带实底背景的「主界面实心度」层。z-index -1
      // 铺在全部内容之下，alpha = 0.9×(1-强度)：0% 近原版实心，100% 全玻璃。
      // 主界面的明暗由此层大范围连续响应；颜色取 sweep 统计出的页面表面
      // 色均值（按面积加权），自动跟随深浅主题——不能用 body 文字色判断，
      // DeepSeek 的文字色只设在内层容器，body 是默认黑色会误判。
      if (!document.__mygoGlassVeil && document.body) {
        var veil = document.createElement('div');
        veil.id = '__mygo-veil';
        veil.setAttribute('aria-hidden', 'true');
        veil.style.cssText = 'position: fixed; inset: 0; z-index: -1;' +
          ' pointer-events: none; transition: none;';
        document.body.appendChild(veil);
        document.__mygoGlassVeil = veil;
      }
      sweep();
      updateVeil();
      compactState();
      dragStrip();
      clearWriting();
    } catch (e) {}
  }
  // __mygoGlassSetStrength：设置窗口的玻璃强度滑动条实时调用（0~1）。
  window.__mygoGlassSetStrength = function (v) {
    var prev = strength;
    strength = Math.max(0, Math.min(1, v));
    if (strength <= 0 || prev <= 0) {
      run(); // 0 恢复原样 / 从 0 起步：全量
      return;
    }
    // 拖滑条：按缓存原色直接重写，不做 getComputedStyle（布局强制读取
    // 是 CPU 大头）；background 写入只触发重绘不触发布局。
    var k = 1 - strength;
    for (var i = 0; i < touched.length; i++) {
      var el = touched[i];
      if (!el.isConnected) continue;
      var o = el.__mygoOrig;
      if (!o) continue;
      setBg(el, el.__mygoChrome
        ? 'rgba(' + o[0] + ',' + o[1] + ',' + o[2] + ',0)'
        : 'rgba(' + o[0] + ',' + o[1] + ',' + o[2] + ',' +
          (o[3] * k).toFixed(3) + ')');
    }
    clearWriting();
    rebuildPseudo();
    updateVeil();
    compactState();
  };
  // burst 主题切换快速收敛：页面重绘是渐进的，内联底色要等周期扫描才
  // 刷新，会显得"一步一步"变色。切主题后连跑几轮把颜色一次拉齐，期间
  // 禁掉过渡动画。
  function burst() {
    try {
      document.documentElement.classList.add('__mygo-retheme');
    } catch (e) {}
    if (window.__mygoGlassBurstT) clearTimeout(window.__mygoGlassBurstT);
    // 密集收敛：页面主题落地时机不受控（React 渐进重绘），多跑几轮
    // 覆盖延迟落地；每轮改色都是瞬时的（元素过渡已禁）。
    [0, 80, 200, 450, 900, 1500, 2400].forEach(function (d) {
      setTimeout(run, d);
    });
    window.__mygoGlassBurstT = setTimeout(function () {
      try {
        document.documentElement.classList.remove('__mygo-retheme');
      } catch (e) {}
    }, 3000);
  }
  try {
    var mq = matchMedia('(prefers-color-scheme: dark)');
    if (mq.addEventListener) mq.addEventListener('change', burst);
    else if (mq.addListener) mq.addListener(burst);
  } catch (e) {}
  // ---- 输入框滚动收缩（独立于玻璃强度，0% 也可用）----
  // 向下滚动看历史时把输入框收成一行（芯片排隐藏、按钮浮右下），
  // 不遮挡输出；滚回底部或聚焦输入框时恢复。
  var compactStyle = document.createElement('style');
  compactStyle.textContent =
    ' html[data-mygo-compact] [data-mygo-composer] [data-mygo-area] {' +
    ' height: auto !important; min-height: 0 !important; }' +
    ' html[data-mygo-compact] [data-mygo-composer] textarea {' +
    ' min-height: 32px !important; height: 32px !important;' +
    ' max-height: 32px !important; padding-top: 6px !important;' +
    ' padding-bottom: 2px !important; padding-right: 104px !important; }' +
    ' html[data-mygo-compact] [data-mygo-composer] [data-mygo-chip] {' +
    ' display: none !important; }' +
    ' html[data-mygo-compact] [data-mygo-composer] [data-mygo-tools] {' +
    ' position: absolute !important; right: 10px !important;' +
    ' bottom: 6px !important; height: 32px !important; min-height: 0' +
    ' !important; width: auto !important; padding: 0 !important;' +
    ' background: transparent !important; }';
  (document.head || document.documentElement).appendChild(compactStyle);
  var compactOn = false;
  var lastFocusAt = 0;
  function tagComposer() {
    var ta = document.querySelector('textarea');
    if (!ta || ta.__mygoTagged) return;
    // 输入卡片 = textarea 祖先里第一个圆角 >= 16 的容器。
    var card = ta.parentElement;
    while (card && card !== document.body &&
        parseFloat(getComputedStyle(card).borderRadius) < 16) {
      card = card.parentElement;
    }
    if (!card || card === document.body) return;
    ta.__mygoTagged = 1;
    card.setAttribute('data-mygo-composer', '');
    var w = ta.parentElement;
    while (w && w !== card) {
      w.setAttribute('data-mygo-area', '');
      w = w.parentElement;
    }
    // 芯片（深度思考/智能搜索）及其外壳标记隐藏；包含芯片、高<=80 的
    // 最外层 = 工具排（含附件/发送按钮）。
    var all = card.querySelectorAll('*');
    for (var i = 0; i < all.length; i++) {
      var t = (all[i].textContent || '').trim();
      if (t !== '深度思考' && t !== '智能搜索') continue;
      all[i].setAttribute('data-mygo-chip', '');
      if (all[i].parentElement) all[i].parentElement.setAttribute('data-mygo-chip', '');
      var row = all[i].parentElement, best = row;
      while (row && row !== card) {
        if (row.getBoundingClientRect().height > 80) break;
        best = row;
        row = row.parentElement;
      }
      if (best) best.setAttribute('data-mygo-tools', '');
    }
  }
  function compactState() {
    try {
      tagComposer();
      var ta = document.querySelector('textarea');
      var card = ta && ta.closest('[data-mygo-composer]');
      // 启动时输入框自带 autofocus：聚焦只在 2.5 秒内保护展开（点了才
      // 算），否则滚动看历史时永远收不起来；有文字时也不收缩。
      var justFocused = !!(card && card.contains(document.activeElement)) &&
        (Date.now() - lastFocusAt) < 2500;
      var hasText = !!(ta && ta.value && ta.value.trim());
      var sc = window.__mygoScrollEl;
      var dist = sc ? sc.scrollHeight - sc.scrollTop - sc.clientHeight
        : document.documentElement.scrollHeight - window.scrollY - window.innerHeight;
      var want = !justFocused && !hasText && dist > 150;
      // 页面会覆写 html.className（notranslate 等），类名会被冲掉：
      // 改用属性标记并自愈补挂。
      var html = document.documentElement;
      if (want !== compactOn || html.hasAttribute('data-mygo-compact') !== want) {
        compactOn = want;
        if (want) html.setAttribute('data-mygo-compact', '');
        else html.removeAttribute('data-mygo-compact');
      }
    } catch (e) {}
  }
  document.addEventListener('scroll', function (e) {
    var t = e.target;
    if (t && t.nodeType === 1 && t.scrollHeight - t.clientHeight > 500) {
      window.__mygoScrollEl = t;
    }
    compactState();
  }, true);
  document.addEventListener('focusin', function () {
    lastFocusAt = Date.now();
    compactState();
  });
  document.addEventListener('focusout', function () {
    setTimeout(compactState, 80);
  });
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', run);
  } else {
    run();
  }
  // ===== 事件驱动的增量刷新（替代定时全页扫描）=====
  // SPA 每刻都在生成新元素；只对新增/变化的元素排队补玻璃，空闲时零成本。
  // 旧版：MutationObserver 去抖 300ms 后整页全扫 + 每 900ms 再全扫，每元素
  // 3 次 computed 强制布局读取 + 多次写入——长对话下渲染进程常年 20~40%
  // CPU（实测采样全是整页 layout）。现在：全量只在启动/主题切换/拖滑条
  // 跨 0 时发生，日常只有增量。
  var dirtyQueue = [];
  function queueDirty(el) {
    if (!el || el.nodeType !== 1 || el.__mygoDirty) return;
    el.__mygoDirty = true;
    dirtyQueue.push(el);
  }
  function queueSubtree(root) {
    queueDirty(root);
    if (root.querySelectorAll) {
      var all = root.querySelectorAll('*');
      for (var i = 0; i < all.length; i++) queueDirty(all[i]);
    }
  }
  // processOne 给单个元素补玻璃：先撤 data 标记再读伪元素真实色（规则
  // 不指向它时读到的才是主题原色），随后按全量扫描同样的规则分类、渐变。
  function processOne(el) {
    el.__mygoDirty = false;
    if (!el.isConnected) return;
    if (el === document.__mygoGlassVeil) return; // 磨砂底是自家层，不参与渐变
    var r = el.getBoundingClientRect();
    if (r.width === 0 && r.height === 0) return;
    el.removeAttribute('data-mygo-pb');
    el.removeAttribute('data-mygo-pa');
    el.removeAttribute('data-mygo-pc');
    el.removeAttribute('data-mygo-pi');
    var cs = getComputedStyle(el);
    var overlay = (cs.position === 'fixed' || cs.position === 'absolute') &&
      r.right >= window.innerWidth - 340 &&
      r.left >= window.innerWidth - 400 && r.width <= 320 &&
      el.tagName !== 'BUTTON' && el.getAttribute('role') !== 'button' &&
      !/(^|\s)ds-button/.test(el.className || '') &&
      !el.querySelector('.ds-button, button, [role="button"]');
    if (overlay) el.setAttribute('data-mygo-po', '');
    var inOverlay = overlay || !!el.closest('[data-mygo-po]');
    var isChrome = inOverlay ||
      (r.height <= 64 && r.width >= 0.45 * window.innerWidth) ||
      cs.position === 'sticky';
    var pb = getComputedStyle(el, '::before');
    var pbPainted = pb.content && pb.content !== 'none' && pb.backgroundColor &&
      pb.backgroundColor !== 'rgba(0, 0, 0, 0)';
    var pbImg = pb.content && pb.content !== 'none' && pb.backgroundImage &&
      pb.backgroundImage !== 'none';
    var pa = getComputedStyle(el, '::after');
    var paPainted = pa.content && pa.content !== 'none' && pa.backgroundColor &&
      pa.backgroundColor !== 'rgba(0, 0, 0, 0)';
    var paImg = pa.content && pa.content !== 'none' && pa.backgroundImage &&
      pa.backgroundImage !== 'none';
    if (isChrome) {
      if (pbPainted || paPainted) el.setAttribute('data-mygo-pc', '');
    } else {
      if (pbPainted) {
        var ib = pseudoId(pseudoB, pb.backgroundColor);
        if (ib >= 0) el.setAttribute('data-mygo-pb', ib);
      }
      if (paPainted) {
        var ia = pseudoId(pseudoA, pa.backgroundColor);
        if (ia >= 0) el.setAttribute('data-mygo-pa', ia);
      }
    }
    if (pbImg || paImg) el.setAttribute('data-mygo-pi', '');
    var painted =
      (cs.backgroundColor && cs.backgroundColor !== 'rgba(0, 0, 0, 0)') ||
      (cs.backgroundImage && cs.backgroundImage !== 'none');
    if (!painted) return;
    fade(el, r, inOverlay);
  }
  // pruneStats 把已脱离 DOM 的元素贡献从磨砂底取色里减掉：SPA 替换骨架
  // 时旧元素不会走 restore，不清理会让统计漂向骨架色。
  function pruneStats() {
    for (var i = 0; i < touched.length; i++) {
      var el = touched[i];
      if (!el.isConnected && el.__mygoStatW) {
        stats.wsum -= el.__mygoStatW;
        stats.rsum -= el.__mygoStatR;
        stats.gsum -= el.__mygoStatG;
        stats.bsum -= el.__mygoStatB;
        el.__mygoStatW = 0;
      }
    }
  }
  function processQueue() {
    if (strength <= 0) {
      for (var q = 0; q < dirtyQueue.length; q++) {
        dirtyQueue[q].__mygoDirty = false;
      }
      dirtyQueue = [];
      return;
    }
    if (!dirtyQueue.length) return;
    var budget = 400; // 单次上限，余量下一轮，避免长任务卡输入
    var q = dirtyQueue;
    dirtyQueue = [];
    var overflow = false;
    for (var i = 0; i < q.length; i++) {
      if (i >= budget) {
        overflow = true;
        if (q[i].__mygoDirty) dirtyQueue.push(q[i]);
        continue;
      }
      try {
        processOne(q[i]);
      } catch (e) {}
    }
    if (overflow) setTimeout(processQueue, 60);
    clearWriting();
    rebuildPseudo();
    // 增量刷新后磨砂底必须跟着更新：启动时全扫发生在骨架屏上，SPA 长出
    // 真界面后颜色只在增量里出现——不更新就停在骨架色，直到下次拖滑块。
    pruneStats();
    updateVeil();
  }
  var queueT = 0;
  new MutationObserver(function (muts) {
    for (var i = 0; i < muts.length; i++) {
      var m = muts[i];
      if (m.type === 'childList') {
        for (var j = 0; j < m.addedNodes.length; j++) {
          queueSubtree(m.addedNodes[j]);
        }
      } else {
        var el = m.target;
        // 自家写入（wrote 标记）不算变化，避免自我反馈循环。
        if (el && el.nodeType === 1 && !el.__mygoWriting) queueDirty(el);
      }
    }
    clearTimeout(queueT);
    // 逐帧即时处理：观察器回调本来就是合批的（每帧至多一次），直接跑
    // 队列即可，新元素当帧就带上玻璃——去掉人为延迟后启动"切换感"归零。
    // 大批量（首屏渲染）走预算切片，余量 60ms 后续跑，不卡输入。
    processQueue();
  }).observe(document.documentElement, {
    childList: true, subtree: true,
    attributes: true, attributeFilter: ['class', 'style']
  });
  // 兜底：每 90 秒全量校正一次（覆盖漏网变化）；日常零全扫。
  setInterval(run, 90000);
  window.__mygoGlassErr = ''; // 初始化完整走完：清掉历史失败记录
  } catch (e) {
    // 初始化失败：记下错误并撤掉幂等守卫，让后续注入（导航/定时补发）
    // 自动重试——旧版守卫先置位、崩溃后所有重注入都被挡在门外，玻璃永久失效。
    window.__mygoGlassErr = String(e && e.stack || e);
    window.__mygoGlassOn = 0;
  }
})()`

// glassDebugScript 仅在 MYGO_DEBUG_GLASS 置位时附加：把玻璃注入的运行
// 统计写进 document.title（窗口标题随之同步），供 mygo-automation 从
// 外部读取，判断脚本是否执行、清了多少、是否还有大块底色残留。
const glassDebugScript = `
setInterval(function () {
  try {
    var s = window.__mygoGlassStats || {};
    var big = 0, who = '', v = window.innerWidth * window.innerHeight;
    var els = document.querySelectorAll('body *');
    for (var i = 0; i < els.length; i++) {
      var r = els[i].getBoundingClientRect();
      if (r.width * r.height >= 0.25 * v) {
        var m = /rgba?\(([^)]+)\)/.exec(getComputedStyle(els[i]).backgroundColor || '');
        var p = m ? m[1].split(',') : [];
        var alpha = (p.length > 3) ? parseFloat(p[3]) : 1;
        if (m && alpha > 0.001 && !who) {
          who = els[i].tagName + '.' + String(els[i].className || '').slice(0, 20) +
            '@' + alpha.toFixed(2);
        }
        if (m && alpha > 0.85) big++;
      }
    }
    document.title = '[g ' + (window.__mygoGlassOn ? 1 : 0) +
      ' f=' + (s.faded || 0) + ' big=' + big + ' ' + who + ']';
  } catch (e) {
    document.title = '[g err:' + e + ']';
  }
}, 2000);`

// ---------------- 页面注入脚本 ----------------

// clickBy 遍历页面中可点击元素执行匹配，返回命中并点击的元素。
// DeepSeek 的按钮是 div.ds-button（无 aria-label、无文字、纯图标），
// 因此图标按钮按其 SVG path 的 d 属性前缀识别（PanelLeft = 侧栏开关，
// 方框铅笔 = 开启新对话），带文字的按钮按文案识别。以下脚本注入页面执行。
const toggleSiderScript = `
(function () {
  function visible(el) {
    var r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  }
  var els = document.querySelectorAll('.ds-button');
  for (var i = 0; i < els.length; i++) {
    if (!visible(els[i])) continue;
    var p = els[i].querySelector('svg path');
    if (p && (p.getAttribute('d') || '').indexOf('M9.67272 0.522841') === 0) {
      els[i].click();
      return 'icon';
    }
  }
  var kw = ['收起边栏', '打开边栏', '展开边栏', 'Close sidebar', 'Open sidebar'];
  els = document.querySelectorAll('[tabindex], [role="button"], button, a, .ds-button');
  for (var i = 0; i < els.length; i++) {
    var el = els[i];
    if (!visible(el)) continue;
    var name = ((el.getAttribute('aria-label') || '') + ' ' +
      (el.getAttribute('title') || '')).trim();
    var txt = (el.textContent || '').trim();
    for (var k = 0; k < kw.length; k++) {
      if (name === kw[k] || txt === kw[k]) { el.click(); return 'text:' + kw[k]; }
    }
  }
  return 'notfound';
})()
`

// newChatScript 点击 DeepSeek 自带的新对话按钮（⌘N）：
// 展开侧栏时是带「开启新对话」文字的按钮，收起时是顶栏的方框铅笔
// 图标按钮；都不命中时返回 notfound，Go 侧回退为导航到首页。
const newChatScript = `
(function () {
  function visible(el) {
    var r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0;
  }
  var kw = ['开启新对话', '新建对话', 'New chat', 'New Chat'];
  var els = document.querySelectorAll('[tabindex], [role="button"], button, a, .ds-button');
  for (var i = 0; i < els.length; i++) {
    var el = els[i];
    if (!visible(el)) continue;
    var name = ((el.getAttribute('aria-label') || '') + ' ' +
      (el.getAttribute('title') || '')).trim();
    var txt = (el.textContent || '').trim();
    for (var k = 0; k < kw.length; k++) {
      if (name === kw[k] || txt === kw[k]) { el.click(); return 'text:' + kw[k]; }
    }
  }
  var bs = document.querySelectorAll('.ds-button');
  for (var i = 0; i < bs.length; i++) {
    if (!visible(bs[i])) continue;
    var p = bs[i].querySelector('svg path');
    if (p && (p.getAttribute('d') || '').indexOf('M8 0.599609') === 0) {
      bs[i].click();
      return 'icon';
    }
  }
  return 'notfound';
})()
`

// isDeepseekHost 判断 URL 是否为 DeepSeek 站内地址（deepseek.com 或其子域），
// 只认 host 精确后缀，拒绝 deepseek.com.evil.com 之类的伪装域名。
func isDeepseekHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "deepseek.com" || strings.HasSuffix(host, ".deepseek.com")
}

// ---------------- 页面脚本执行 ----------------

// evalAsync 在独立 goroutine 里执行页面脚本，完成后调用 done（可为 nil）。
//
// Windows 移植关键修复：mygo.Page.Eval 会阻塞到页面回包，而回包由主线程
// 消息循环派发；mygo 的页面事件回调（OnDidNavigate 等）与 ui 渲染回调恰好
// 在主线程执行——在那里同步调用 Eval 会让主线程等待一个只有主线程能派发
// 的回包，直接锁死：WebView2 的一切回调（标题、脚本结果、导航事件）随之
// 饿死，启动 1 秒内即白屏（macOS 后端回调派发路径不同，同样的代码在 Mac
// 正常）。因此凡可能落在主线程的 Eval 一律走本函数；5 秒超时保证
// goroutine 不泄漏。
func evalAsync(p *mygo.Page, code string, done func(any, error)) {
	if p == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := p.EvalContext(ctx, code)
		if done != nil {
			done(res, err)
		}
	}()
}

// ---------------- 持久化：状态与设置 ----------------

// sessionEntry 是一条最近会话记录。
type sessionEntry struct {
	URL   string `json:"url"`
	Title string `json:"title"`
}

// settings 是设置窗口管理的偏好。
type settings struct {
	RestoreSession    bool    `json:"restoreSession"`    // 启动时恢复上次会话
	FollowSystemTheme bool    `json:"followSystemTheme"` // 页面深浅色跟随系统
	AlwaysOnTop       bool    `json:"alwaysOnTop"`       // 主窗口置顶
	GlassStrength     float64 `json:"glassStrength"`     // 玻璃强度 0~100
	GlobalHotkey      string  `json:"globalHotkey"`      // 全局快捷键（accelerator 语法，空=不启用）
}

// appState 是持久化的全部状态，存于 ~/Library/Application Support/DeepSeek。
type appState struct {
	URL      string         `json:"url"` // 上次所在的会话页
	Recent   []sessionEntry `json:"recent"`
	Settings settings       `json:"settings"`
}

var (
	stateMu sync.Mutex
	state   = appState{Settings: settings{RestoreSession: true, FollowSystemTheme: true, GlassStrength: 50}}
)

// stateFile 返回状态文件路径（应用自己的用户数据目录）。
func stateFile() string {
	dir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "app-state.json")
}

// loadState 读回持久化状态；旧版 last-session.json 的 url 一并迁移。
func loadState() {
	stateMu.Lock()
	defer stateMu.Unlock()
	if p := stateFile(); p != "" {
		migrateOldState(p)
		if b, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(b, &state)
		}
	}
	if !isSessionURL(state.URL) {
		// 迁移旧版状态文件。
		if dir, err := mygo.App.Path(mygo.PathUserData); err == nil {
			if b, err := os.ReadFile(filepath.Join(dir, "last-session.json")); err == nil {
				var old map[string]string
				if json.Unmarshal(b, &old) == nil {
					state.URL = strings.TrimSpace(old["url"])
				}
			}
		}
	}
	if !isSessionURL(state.URL) {
		state.URL = ""
	}
}

// migrateOldState 把改名前（DeepSeek）的用户数据迁移过来：应用名决定
// PathUserData，改名会让设置/最近会话/窗口位置从头开始。新文件已存在时
// 不动（以新数据为准）。
func migrateOldState(cur string) {
	if _, err := os.Stat(cur); err == nil {
		return
	}
	old := filepath.Join(filepath.Dir(filepath.Dir(cur)), "DeepSeek", "app-state.json")
	b, err := os.ReadFile(old)
	if err != nil || len(b) == 0 {
		return
	}
	if err := os.WriteFile(cur, b, 0o600); err == nil {
		log.Printf("已迁移旧状态: %s -> %s", old, cur)
	}
}

// saveState 写回持久化状态。
func saveState() {
	stateMu.Lock()
	defer stateMu.Unlock()
	p := stateFile()
	if p == "" {
		return
	}
	b, err := json.Marshal(state)
	if err != nil {
		return
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		log.Printf("保存状态失败: %v", err)
	}
}

// isSessionURL 判断是否为 DeepSeek 的会话页地址。
func isSessionURL(u string) bool {
	return strings.HasPrefix(u, "https://chat.deepseek.com/a/")
}

// noteSession 把会话记入最近列表（去重置顶，截断到 maxRecent）。
func noteSession(u, title string) {
	if !isSessionURL(u) {
		return
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	rest := state.Recent[:0]
	for _, e := range state.Recent {
		if e.URL != u {
			rest = append(rest, e)
		}
	}
	entry := sessionEntry{URL: u, Title: strings.TrimSpace(title)}
	state.Recent = append([]sessionEntry{entry}, rest...)
	if len(state.Recent) > maxRecent {
		state.Recent = state.Recent[:maxRecent]
	}
	state.URL = u
}

// recentSnapshot 返回最近会话的副本（供 UI 遍历）。
func recentSnapshot() []sessionEntry {
	stateMu.Lock()
	defer stateMu.Unlock()
	out := make([]sessionEntry, len(state.Recent))
	copy(out, state.Recent)
	return out
}

// scrapedLink 是从 DeepSeek 侧边栏抓到的一条会话链接。
type scrapedLink struct {
	U string `json:"u"`
	T string `json:"t"`
}

// mergeScraped 把侧边栏抓取到的会话并入最近列表（已有的不动，
// 新条目按侧边栏顺序追加在尾部，整体截断到 maxRecent）。
// 返回是否有变更（调用方负责 saveState，避免持锁写盘）。
func mergeScraped(links []scrapedLink) bool {
	stateMu.Lock()
	defer stateMu.Unlock()
	changed := false
	for _, l := range links {
		if !isSessionURL(l.U) {
			continue
		}
		title := strings.TrimSpace(l.T)
		if title == "" {
			continue
		}
		found := false
		for _, e := range state.Recent {
			if e.URL == l.U {
				found = true
				break
			}
		}
		if !found {
			state.Recent = append(state.Recent, sessionEntry{URL: l.U, Title: title})
			changed = true
		}
	}
	if len(state.Recent) > maxRecent {
		state.Recent = state.Recent[:maxRecent]
		changed = true
	}
	return changed
}

// demoFlyoutOnStart 仅供 e2e 构建（automation_e2e.go）置位：启动后自动
// 弹出托盘面板以便截图验证；正式构建恒为 false。
var demoFlyoutOnStart bool

// ---------------- 应用状态 ----------------

// app 是窗口的状态。
type app struct {
	win        *mygo.Window
	wv         *mygo.WebView
	page       *mygo.Page
	tray       *mygo.Tray
	flyout     *mygo.Window // 托盘弹出层，打开时非 nil
	settingsW  *mygo.Window // 设置窗口，打开时非 nil
	title      string       // 当前对话标题（页面标题）
	currentURL string       // 当前页面地址
	loading    bool         // 页面尚未就绪时显示载入提示
	loadErr    string       // 页面未能显示时的诊断信息（原生层呈现）
	hotkeyErr  string       // 全局快捷键注册失败的说明（设置界面显示）
	hotkeyRec  bool         // 快捷键录制框是否处于录制中
	quitting   bool         // 为 true 时放行窗口关闭（退出路径）
}

// ---------------- 窗口行为 ----------------

// quit 退出应用：置 quitting 后走正常 Quit 流程。
func (a *app) quit() {
	a.quitting = true
	mygo.App.Quit()
}

// toggleVisible 托盘/菜单「显示 DeepSeek」：有窗口则切换可见性，
// 隐藏时呼出并聚焦。
func (a *app) toggleVisible() {
	if a.win == nil {
		return
	}
	if a.win.IsVisible() {
		a.hideToTray()
	} else {
		a.showWindow()
	}
}

// hideToTray 隐藏窗口并摘掉 Dock 图标（accessory 模式），同时保持应用
// 活跃：活跃的 accessory 应用仍在顶部菜单栏显示自己的菜单（无应用名
// 一项），⌘N/⌘B 等菜单快捷键继续生效。窗口隐藏瞬间 AppKit 会先令应用
// 失活，故稍后重新抢回活跃状态。
func (a *app) hideToTray() {
	if a.win == nil {
		return
	}
	a.win.Hide()
	mygo.App.Dock.Hide()
	time.AfterFunc(150*time.Millisecond, func() {
		if !a.quitting {
			mygo.App.Focus()
		}
	})
}

// showWindow 恢复 Dock 图标（regular 模式，mygo 会顺带激活应用）、
// 显示窗口并聚焦。
func (a *app) showWindow() {
	if a.win == nil {
		return
	}
	mygo.App.Dock.Show()
	if !a.win.IsVisible() {
		a.win.Show()
	}
	mygo.App.Focus()
}

// newConversation 开始一个新对话（⌘N）：优先点击 DeepSeek 自带的新对话
// 按钮（SPA 内切换，即时生效）；找不到按钮时退回导航到首页。
// 窗口隐藏（驻留托盘）时先把窗口唤回。
func (a *app) newConversation() {
	if a.page == nil {
		return
	}
	if a.win != nil && !a.win.IsVisible() {
		a.showWindow()
	}
	evalAsync(a.page, newChatScript, func(res any, err error) {
		if err != nil {
			log.Printf("新对话脚本失败: %v", err)
		}
		if s, ok := res.(string); !ok || s == "notfound" {
			_ = a.page.LoadURL(deepseekURL)
		}
	})
}

// toggleSider 切换 DeepSeek 网页自带的侧边栏（⌘B）。
func (a *app) toggleSider() {
	if a.page == nil {
		return
	}
	evalAsync(a.page, toggleSiderScript, func(res any, err error) {
		if err != nil {
			log.Printf("切换侧栏失败: %v", err)
			return
		}
		if s, ok := res.(string); ok && s == "notfound" {
			log.Printf("切换侧栏: 未找到开关按钮")
		}
	})
}

// toggleAlwaysOnTop 切换主窗口置顶并持久化。
func (a *app) toggleAlwaysOnTop() {
	stateMu.Lock()
	state.Settings.AlwaysOnTop = !state.Settings.AlwaysOnTop
	on := state.Settings.AlwaysOnTop
	stateMu.Unlock()
	if a.win != nil {
		a.win.SetAlwaysOnTop(on)
	}
	saveState()
}

// applyGlobalHotkey 按设置注册全局快捷键（先清掉旧的再注册新的）。空值
// = 不启用；无效组合键或被系统其他程序占用时返回 error 供设置界面显示。
// 触发时显示/隐藏主窗口。accelerator 语法如 "Ctrl+Alt+D"、"CmdOrCtrl+Shift+Space"。
func (a *app) applyGlobalHotkey() error {
	mygo.GlobalShortcut.UnregisterAll()
	stateMu.Lock()
	acc := strings.TrimSpace(state.Settings.GlobalHotkey)
	stateMu.Unlock()
	if acc == "" {
		log.Printf("全局快捷键: 未设置（空）")
		return nil
	}
	if err := mygo.GlobalShortcut.Register(acc, func() {
		log.Printf("全局快捷键触发: %q", acc)
		a.toggleVisible()
	}); err != nil {
		return err
	}
	log.Printf("全局快捷键已注册: %q", acc)
	return nil
}

// keyAccelNames 把 ui.Key 映射为 accelerator 包接受的主键名（单字符或
// 命名键）。逐一列全，不依赖按键常量的数值连续性。
var keyAccelNames = map[ui.Key]string{
	ui.KeyA: "A", ui.KeyB: "B", ui.KeyC: "C", ui.KeyD: "D", ui.KeyE: "E",
	ui.KeyF: "F", ui.KeyG: "G", ui.KeyH: "H", ui.KeyI: "I", ui.KeyJ: "J",
	ui.KeyK: "K", ui.KeyL: "L", ui.KeyM: "M", ui.KeyN: "N", ui.KeyO: "O",
	ui.KeyP: "P", ui.KeyQ: "Q", ui.KeyR: "R", ui.KeyS: "S", ui.KeyT: "T",
	ui.KeyU: "U", ui.KeyV: "V", ui.KeyW: "W", ui.KeyX: "X", ui.KeyY: "Y",
	ui.KeyZ: "Z",
	ui.Key0: "0", ui.Key1: "1", ui.Key2: "2", ui.Key3: "3", ui.Key4: "4",
	ui.Key5: "5", ui.Key6: "6", ui.Key7: "7", ui.Key8: "8", ui.Key9: "9",
	ui.KeyF1: "F1", ui.KeyF2: "F2", ui.KeyF3: "F3", ui.KeyF4: "F4",
	ui.KeyF5: "F5", ui.KeyF6: "F6", ui.KeyF7: "F7", ui.KeyF8: "F8",
	ui.KeyF9: "F9", ui.KeyF10: "F10", ui.KeyF11: "F11", ui.KeyF12: "F12",
	ui.KeyEnter: "Enter", ui.KeySpace: "Space", ui.KeyTab: "Tab",
	ui.KeyBackspace: "Backspace", ui.KeyDelete: "Delete", ui.KeyInsert: "Insert",
	ui.KeyHome: "Home", ui.KeyEnd: "End", ui.KeyPageUp: "PageUp",
	ui.KeyPageDown: "PageDown", ui.KeyLeft: "Left", ui.KeyRight: "Right",
	ui.KeyUp: "Up", ui.KeyDown: "Down",
	ui.KeyMinus: "-", ui.KeyEqual: "=", ui.KeyComma: ",", ui.KeyPeriod: ".",
	ui.KeySlash: "/", ui.KeySemicolon: ";", ui.KeyQuote: "'",
	ui.KeyBracketLeft: "[", ui.KeyBracketRight: "]", ui.KeyBackslash: "\\",
	ui.KeyBackquote: "`",
}

// hotkeyAccel 把修饰键+主键翻译成 accelerator 字符串（规范序
// Super、Ctrl、Alt、Shift，如 "Ctrl+Alt+D"）。ok=false 表示这个组合不能
// 用作全局快捷键：无修饰键的普通键会被全局“抢”成独占按键，必须带至少
// 一个修饰键（F1–F12 例外，本来就是功能键）。
func hotkeyAccel(mods ui.Modifiers, k ui.Key) (string, bool) {
	name := keyAccelNames[k]
	if name == "" {
		return "", false
	}
	var parts []string
	if mods&ui.Super != 0 {
		parts = append(parts, "Super")
	}
	if mods&ui.Ctrl != 0 {
		parts = append(parts, "Ctrl")
	}
	if mods&ui.Alt != 0 {
		parts = append(parts, "Alt")
	}
	if mods&ui.Shift != 0 {
		parts = append(parts, "Shift")
	}
	isF := len(name) == 2 && name[0] == 'F' && name[1] >= '1' && name[1] <= '9' ||
		name == "F10" || name == "F11" || name == "F12"
	if len(parts) == 0 && !isF {
		return "", false
	}
	return strings.Join(append(parts, name), "+"), true
}

// recordHotkey 是快捷键录制框的按键处理（HandleInput）：录制中吞掉所有
// 按键，把组合键录入并注册。Esc 取消，Backspace/Delete 清除。
func (a *app) recordHotkey(ev ui.InputEvent) bool {
	if !a.hotkeyRec || ev.Kind != ui.InputKeyDown || ev.Repeat {
		return a.hotkeyRec
	}
	k := ev.Key
	if k == ui.KeyUnknown {
		// 修饰键单独按下、CapsLock、媒体键等：静默等真正的主键。
		return true
	}
	if ev.Mods == 0 && k == ui.KeyEscape {
		a.hotkeyRec = false
		return true
	}
	if ev.Mods == 0 && (k == ui.KeyBackspace || k == ui.KeyDelete) {
		stateMu.Lock()
		state.Settings.GlobalHotkey = ""
		stateMu.Unlock()
		saveState()
		a.hotkeyErr = ""
		if err := a.applyGlobalHotkey(); err != nil {
			a.hotkeyErr = err.Error()
		}
		a.hotkeyRec = false
		return true
	}
	acc, ok := hotkeyAccel(ev.Mods, k)
	if !ok {
		// 留在录制态等下一个组合。
		a.hotkeyErr = "请带 Ctrl/Alt/Shift/Win 一起按（F1–F12 可单独用）"
		return true
	}
	stateMu.Lock()
	state.Settings.GlobalHotkey = acc
	stateMu.Unlock()
	saveState()
	a.hotkeyErr = ""
	if err := a.applyGlobalHotkey(); err != nil {
		a.hotkeyErr = err.Error()
		log.Printf("全局快捷键注册失败: %v", err)
	}
	a.hotkeyRec = false
	return true
}

// applyGlass 把玻璃强度同步到网页（设置窗口的滑动条实时调用）。
func (a *app) applyGlass() {
	if a.page == nil {
		return
	}
	stateMu.Lock()
	v := state.Settings.GlassStrength / 100
	stateMu.Unlock()
	script := fmt.Sprintf("window.__mygoGlassSetStrength && window.__mygoGlassSetStrength(%g)", v)
	evalAsync(a.page, script, func(_ any, err error) {
		if err != nil {
			log.Printf("设置玻璃强度失败: %v", err)
		}
	})
}

// openSession 在主窗口打开指定会话页（托盘弹出层点选最近会话）。
func (a *app) openSession(u string) {
	a.showWindow()
	if a.page != nil {
		_ = a.page.LoadURL(u)
	}
}

// ---------------- 托盘弹出层（玻璃） ----------------

// closeFlyout 关闭托盘弹出层（若有）。
func (a *app) closeFlyout() {
	if a.flyout != nil {
		a.flyout.Close()
	}
}

// toggleFlyout 托盘左键：弹出/收起玻璃弹出层（NSPopover，系统材质）。
func (a *app) toggleFlyout() {
	if a.flyout != nil {
		a.closeFlyout()
		return
	}
	a.flyout = mygo.NewFlyout(mygo.FlyoutOptions{
		Tray:      a.tray,
		Placement: mygo.PlacementBottom,
		Gap:       4,
		Width:     300,
		Height:    360,
		Focusable: true,
		Shadow:    true,
		Popover:   true,
		Content:   ui.View(a.flyoutView),
	})
	a.flyout.OnClosed(func() { a.flyout = nil })
}

// flyoutView 构建托盘弹出层：最近会话 + 快捷入口。
func (a *app) flyoutView(c *ui.Context) {
	t := c.Theme()
	c.Root().Background(ui.Transparent)
	box := ui.Column(c).Fill()
	// Popover 模式下系统已画材质（c.Vibrancy() 非空）；其他平台自绘背景。
	if !c.Vibrancy() {
		box.Background(t.Surface).Radius(10).Border(1, t.Border)
	}
	box.Padding(14).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "DeepSeek").FontSize(15).Bold()
			ui.Box(c).Grow(1)
			ui.Text(c, "最近会话").FontSize(11).TextColor(t.TextMuted)
		})
		recent := recentSnapshot()
		if len(recent) == 0 {
			ui.Text(c, "暂无最近会话").FontSize(12).TextColor(t.TextMuted).Padding(6, 8)
		}
		for _, e := range recent {
			e := e
			label := strings.TrimSpace(e.Title)
			if label == "" {
				label = e.URL
			}
			row := ui.Row(c.Key(e.URL)).Padding(6, 8).Radius(6).AlignItems(ui.Center)
			if row.Hovered() {
				row.Background(t.SurfaceHover)
			}
			row.Children(func() {
				ui.Text(c, label).FontSize(13).SingleLine().Grow(1)
			})
			if row.Clicked() {
				a.closeFlyout()
				a.openSession(e.URL)
			}
		}
		ui.Box(c).Grow(1)
		ui.Divider(c)
		ui.Row(c).Gap(8).Children(func() {
			ui.Button(c.Key("fly-new"), "新对话").Grow(1).OnClick(func() {
				a.closeFlyout()
				a.showWindow()
				a.newConversation()
			})
			ui.Button(c.Key("fly-settings"), "设置").Grow(1).OnClick(func() {
				a.closeFlyout()
				a.openSettings()
			})
			ui.Button(c.Key("fly-quit"), "退出").OnClick(a.quit)
		})
	})
}

// ---------------- 设置窗口（材质） ----------------

// openSettings 打开（或聚焦）设置窗口：VibrancySidebar 侧栏材质。
func (a *app) openSettings() {
	if a.settingsW != nil && !a.settingsW.IsDestroyed() {
		a.settingsW.Show()
		a.settingsW.Focus()
		return
	}
	a.settingsW = mygo.NewWindow(mygo.WindowOptions{
		Title:          "设置 — XinSeek",
		Width:          440,
		Height:         560,
		MinWidth:       380,
		MinHeight:      320,
		TitleBarStyle:  mygo.TitleBarHiddenInset,
		TitleBarHeight: titleBarH,
		Vibrancy:       mygo.VibrancySidebar,
		StateKey:       "settings",
		Content:        ui.View(a.settingsView),
	})
	a.settingsW.OnClose(func(*mygo.CloseEvent) { a.settingsW = nil })
}

// settingsView 构建设置界面：开关 + 关于。
func (a *app) settingsView(c *ui.Context) {
	t := c.Theme()
	vibrant := c.Vibrancy()
	if vibrant {
		c.Root().Background(ui.Transparent)
	}
	col := ui.Column(c).Fill().AlignItems(ui.Stretch)
	if !vibrant {
		col.Background(t.Background)
	}
	col.Children(func() {
		bar := c.TitleBar()
		ui.Row(c).Height(titleBarH).Shrink(0).AlignItems(ui.Center).
			Padding(0, 16, 0, bar.Left+16).DragWindow().Children(func() {
			ui.Text(c, "设置").FontSize(15).Bold()
		})
		ui.Divider(c)
		ui.Scroll(c).Grow(1).Children(func() {
			ui.Column(c).Padding(20, 24).Gap(16).Children(func() {
				a.settingRow(c, "restore", "启动时恢复上次会话",
					"启动 DeepSeek 时回到上次所在的对话页。",
					&state.Settings.RestoreSession, nil)
				a.settingRow(c, "theme", "页面跟随系统主题",
					"将网页的深浅色对齐系统外观；关闭后使用网页自己的主题。下次载入页面生效。",
					&state.Settings.FollowSystemTheme, nil)
				a.settingRow(c, "ontop", "窗口置顶",
					"主窗口始终显示在其他窗口之上。",
					&state.Settings.AlwaysOnTop, func(v bool) {
						if a.win != nil {
							a.win.SetAlwaysOnTop(v)
						}
					})
				// 玻璃强度：0% 原版实心外观，100% 全玻璃。
				ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Gap(2).Grow(1).Children(func() {
						ui.Text(c, "玻璃强度").FontSize(13)
						ui.Text(c, "0% 为原版实心外观，100% 全玻璃；页面所有底色随强度连续变透明。").
							FontSize(11).TextColor(t.TextMuted).Wrap()
					})
					sl := ui.Slider(c.Key("glass"), &state.Settings.GlassStrength, 0, 100).
						Width(160).Label("玻璃强度")
					if sl.Changed() {
						saveState()
						a.applyGlass()
					}
				})
				// 全局快捷键（录制式）：点方框进入录制，按下组合键即录入并注册；
				// Esc 取消，Backspace/Delete 清除。留空不启用。录制只由点击
				// 武装一次（Focused 是持续状态，用它武装会每帧复位、永远"还在
				// 听"）；录入成功后方框回显组合键并亮 ✓，明确告知已生效。
				ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
					stateMu.Lock()
					cur := strings.TrimSpace(state.Settings.GlobalHotkey)
					stateMu.Unlock()
					ui.Column(c).Gap(2).Grow(1).Children(func() {
						ui.Text(c, "全局快捷键").FontSize(13)
						switch {
						case a.hotkeyErr != "":
							ui.Text(c, "⚠ "+a.hotkeyErr).FontSize(11).TextColor(t.Danger).Wrap()
						case a.hotkeyRec:
							ui.Text(c, "按下要使用的组合键…（Esc 取消，Backspace 清除）").
								FontSize(11).TextColor(t.TextMuted).Wrap()
						case cur != "":
							ui.Text(c, "✓ 已生效："+cur+"。点方框可重新录制。").
								FontSize(11).TextColor(t.TextMuted).Wrap()
						default:
							ui.Text(c, "任意界面按下即显示/隐藏主窗口。点右侧方框后按下组合键即录制。").
								FontSize(11).TextColor(t.TextMuted).Wrap()
						}
					})
					label, labelCol := cur, t.Text
					borderCol := t.Border
					switch {
					case a.hotkeyRec:
						label, labelCol = "按下组合键…", t.TextMuted
						borderCol = t.Accent
					case label == "":
						label, labelCol = "未设置", t.TextMuted
					}
					rec := ui.Row(c.Key("hotkey")).Width(180).Height(28).Shrink(0).
						AlignItems(ui.Center).Padding(0, 10).Radius(6).Gap(6).
						Background(t.Surface).Border(1, borderCol).
						Focusable().Cursor(ui.CursorPointer).Label("全局快捷键")
					rec.Children(func() {
						ui.Text(c, label).FontSize(12).TextColor(labelCol).SingleLine()
						if !a.hotkeyRec && cur != "" && a.hotkeyErr == "" {
							ui.Text(c, "✓").FontSize(12).TextColor(t.Accent).Bold()
						}
					})
					rec.HandleInput(a.recordHotkey)
					if rec.Clicked() {
						a.hotkeyRec = true // 点击边沿才进入录制
						a.hotkeyErr = ""
					}
					if rec.FocusLeft() {
						a.hotkeyRec = false
					}
				})
				ui.Divider(c)
				ui.Column(c).Gap(4).Children(func() {
					ui.Text(c, "XinSeek").FontSize(13).Bold()
					ui.Textf(c, "版本 %s · MyGo v0.10.0", appVersion).FontSize(12).TextColor(t.TextMuted)
					ui.Text(c, "非官方客户端：复用 DeepSeek 免费网页版，不接入自有模型或付费 API。").
						FontSize(12).TextColor(t.TextMuted)
				})
			})
		})
	})
}

// settingRow 是一行设置：左侧标题+说明，右侧开关；changed 在开关变化时
// 收到新值（nil 表示无需额外动作）。
func (a *app) settingRow(c *ui.Context, key, title, desc string, bound *bool, changed func(bool)) {
	ui.Row(c).Gap(16).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Gap(2).Grow(1).Children(func() {
			ui.Text(c, title).FontSize(13)
			ui.Text(c, desc).FontSize(11).TextColor(c.Theme().TextMuted).Wrap()
		})
		sw := ui.Switch(c.Key(key), bound).Label(title)
		if sw.Changed() {
			saveState()
			if changed != nil {
				changed(*bound)
			}
		}
	})
}

// ---------------- 视图 ----------------

// view 构建主窗口界面：整个窗口是 DeepSeek 网页，浮在窗口玻璃上
// （WindowOptions.Transparent + VibrancyGlass + WebViewOptions.Transparent，
// 页面底色由 glassScript 打透明）。
func (a *app) view(c *ui.Context) {
	if c.Vibrancy() {
		c.Root().Background(ui.Transparent)
	}
	ui.Box(c).Fill().Children(func() {
		if a.wv != nil {
			ui.WebView(c, a.wv).Fill()
		}
		// 冷启动时页面是透明的（玻璃需要），就绪前给一个载入提示，
		// 免得窗口看起来是一块空玻璃。
		if a.loading {
			ui.Box(c).Absolute().Fill().Center().Children(func() {
				ui.Text(c, "正在载入 DeepSeek…").FontSize(13).TextColor(c.Theme().TextMuted)
			})
		}
		// 页面没能显示时，直接把诊断信息画在窗口上：Windows 端 WebView
		// 渲染失败时窗口只剩透明，必须由原生层出面说明发生了什么。
		if a.loadErr != "" {
			ui.Box(c).Absolute().Fill().Center().Children(func() {
				ui.Column(c).Gap(10).Padding(32).Children(func() {
					ui.Text(c, "页面未能显示").FontSize(15)
					ui.Text(c, a.loadErr).FontSize(11).TextColor(c.Theme().TextMuted)
				})
			})
		}
	})
}

// ---------------- 菜单 ----------------

// menu 构建应用菜单，快捷键都在这里注册。
func (a *app) menu() *mygo.Menu {
	file := []*mygo.MenuItem{
		{Label: "新对话", Accelerator: "CmdOrCtrl+N", Click: func(*mygo.MenuItem, *mygo.Window) { a.newConversation() }},
		mygo.Separator(),
		{Label: "设置…", Accelerator: "CmdOrCtrl+,", Click: func(*mygo.MenuItem, *mygo.Window) { a.openSettings() }},
		mygo.Separator(),
		{Role: mygo.RoleClose},
	}
	view := []*mygo.MenuItem{
		{Label: "切换边栏", Accelerator: "CmdOrCtrl+B", Click: func(*mygo.MenuItem, *mygo.Window) { a.toggleSider() }},
		{Label: "窗口置顶", Accelerator: "CmdOrCtrl+T", Click: func(*mygo.MenuItem, *mygo.Window) { a.toggleAlwaysOnTop() }},
		mygo.Separator(),
		{Label: "重新载入", Accelerator: "CmdOrCtrl+R", Click: func(*mygo.MenuItem, *mygo.Window) {
			if a.page != nil {
				a.page.Reload()
			}
		}},
		{Label: "强制重新载入", Accelerator: "CmdOrCtrl+Shift+R", Click: func(*mygo.MenuItem, *mygo.Window) {
			if a.page != nil {
				a.page.ReloadIgnoringCache()
			}
		}},
		mygo.Separator(),
		{Role: mygo.RoleResetZoom},
		{Role: mygo.RoleZoomIn},
		{Role: mygo.RoleZoomOut},
		mygo.Separator(),
		{Role: mygo.RoleToggleFullScreen},
	}
	history := []*mygo.MenuItem{
		{Label: "后退", Accelerator: "CmdOrCtrl+[", Click: func(*mygo.MenuItem, *mygo.Window) {
			if a.page != nil {
				a.page.GoBack()
			}
		}},
		{Label: "前进", Accelerator: "CmdOrCtrl+]", Click: func(*mygo.MenuItem, *mygo.Window) {
			if a.page != nil {
				a.page.GoForward()
			}
		}},
	}
	return mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Label: "文件", Submenu: file},
		{Role: mygo.RoleEditMenu},
		{Label: "显示", Submenu: view},
		{Label: "历史", Submenu: history},
		{Role: mygo.RoleWindowMenu},
	})
}

// ---------------- 主窗口 ----------------

// startWindow 创建（或重建）主窗口与其 webview。窗口因未知路径被
// 真正关闭时，OnWindowAllClosed 兜底重建，应用不退出。
func (a *app) startWindow() {
	if a.win != nil && !a.win.IsDestroyed() {
		a.showWindow()
		return
	}
	stateMu.Lock()
	restore := state.Settings.RestoreSession
	followTheme := state.Settings.FollowSystemTheme
	alwaysOnTop := state.Settings.AlwaysOnTop
	lastURL := state.URL
	stateMu.Unlock()

	// 窗口玻璃模式：默认整窗玻璃（Transparent + VibrancyGlass）。
	// Windows 上与 WebView2 的组合有兼容性风险（两台删过 Edge 的机器
	// 引擎起不来，归因未定），留 DEEPSEEK_GLASS_WINDOW=safe 后手：普通
	// 不透明窗口 + 标准 WebView，排查/应急时用。
	glassMode := "full"
	if runtime.GOOS == "windows" && os.Getenv("DEEPSEEK_GLASS_WINDOW") == "safe" {
		glassMode = "safe"
	}
	log.Printf("窗口玻璃模式: %s", glassMode)
	wopts := mygo.WindowOptions{
		Title:             appTitle,
		Width:             1180,
		Height:            760,
		MinWidth:          720,
		MinHeight:         480,
		StateKey:          "main", // mygo 自动记忆窗口位置/尺寸/全屏状态
		TitleBarStyle:     mygo.TitleBarHiddenInset,
		TitleBarHeight:    titleBarH,
		HideWindowButtons: true, // 连红绿灯一起隐藏：纯内容窗口
		Transparent:       glassMode != "safe",
		AlwaysOnTop:       alwaysOnTop,
		Content:           ui.View(a.view),
	}
	if glassMode == "full" {
		wopts.Vibrancy = mygo.VibrancyGlass
	}
	a.win = mygo.NewWindow(wopts)
	a.loading = true // 页面就绪前显示载入提示
	// 兜底：15 秒后无论如何撤下载入提示；页面仍未就绪时亮出诊断信息。
	// Eval 可能永远不返回（WebView2 引擎未就绪），限时等待，绝不把
	// 诊断面板卡死在这里。
	time.AfterFunc(15*time.Second, func() {
		if a.loading {
			a.loading = false
			state := "webview 未创建"
			if a.page != nil {
				ch := make(chan string, 1)
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					if res, err := a.page.EvalContext(ctx, `JSON.stringify({ready: document.readyState, url: location.href, title: document.title, bodyLen: document.body ? document.body.innerHTML.length : -1})`); err == nil {
						ch <- fmt.Sprintf("%v", res)
					} else {
						ch <- "页面状态读取失败: " + err.Error()
					}
				}()
				select {
				case s := <-ch:
					state = s
				case <-time.After(3 * time.Second):
					state = "webview 引擎未就绪：页面操作 3 秒无响应"
				}
			}
			a.loadErr = "页面在 15 秒内未就绪。\n诊断：" + state + "\n\n若提示引擎未就绪，常见原因：\n1. WebView2 运行时被破坏：重装\n   winget install Microsoft.EdgeWebView2Runtime\n2. exe 所在目录无写权限：把程序放到桌面再试\n\n或把 exe 旁的 deepseek-debug.log 发回反馈。"
			if a.win != nil && !a.win.IsDestroyed() {
				a.win.Invalidate()
			}
		}
	})
	if runtime.GOOS == "windows" {
		// 12 秒后看 msedgewebview2.exe 起没起：进程不在 = 运行时没拉起来。
		time.AfterFunc(12*time.Second, func() {
			// 静默执行：不隐藏的话 GUI 进程拉起控制台命令会闪一个黑窗。
			cmd := exec.Command("tasklist", "/FI", "IMAGENAME eq msedgewebview2.exe")
			hideExecWindow(cmd)
			out, err := cmd.CombinedOutput()
			log.Printf("msedgewebview2 进程检测: err=%v out=%s", err, strings.TrimSpace(string(out)))
		})
	}
	// 启动恢复：上次在某个会话页时直接回到那里，否则进首页。
	if runtime.GOOS == "windows" && !webview2Present() {
		log.Printf("未检测到 WebView2 Runtime（EdgeWebView 目录不存在）")
		a.loading = false
		a.loadErr = "未检测到 WebView2 运行时。\n\n删除 Edge 的清理工具常把 WebView2 运行时\n一并移除，依赖它的应用都会白屏。\n\n请安装 WebView2 Runtime（任选其一）：\n1. 命令行执行：winget install Microsoft.EdgeWebView2Runtime\n2. 微软官网下载：\nhttps://developer.microsoft.com/microsoft-edge/webview2/\n\n装好后重开本窗口。"
		a.win.Invalidate()
		return
	}
	startURL := deepseekURL
	if restore && lastURL != "" {
		startURL = lastURL
	}
	// 组装注入脚本。拼接必须用 ";\n"：JS 不会在以 ( 开头的行前自动
	// 加分号（ASI），`)()` 与 `(function` 相邻会被解析成函数调用，
	// 整段脚本在运行时炸掉（实测报 "… is not a function"）。
	stateMu.Lock()
	glass0 := state.Settings.GlassStrength / 100
	stateMu.Unlock()
	initJS := fmt.Sprintf("window.__mygoGlassInit = %g; window.__mygoPlatform = %q", glass0, runtime.GOOS)
	parts := []string{initJS, glassScript}
	if followTheme {
		parts = append([]string{themeFixScript}, parts...)
	}
	if os.Getenv("MYGO_DEBUG_GLASS") != "" {
		parts = append(parts, glassDebugScript)
	}
	preload := strings.Join(parts, ";\n")
	wvo := mygo.WebViewOptions{
		URL:         startURL,
		Transparent: glassMode != "safe",
		Page: mygo.PageOptions{
			UserAgent:     pageUserAgent(),
			PreloadScript: preload,
		},
	}
	if glassMode == "safe" {
		wvo.BackgroundColor = "white" // 保守模式：不透明底色
	} else {
		wvo.BackgroundColor = "transparent" // 页面绘制前的兜底底色也透明
	}
	wv, err := a.win.NewWebView(wvo)
	if err != nil {
		log.Printf("创建 webview 失败: %v", err)
		a.loading = false
		a.loadErr = fmt.Sprintf("WebView 创建失败：%v\n\n常见原因：系统缺少 WebView2 运行时\n（精简版 Win11 常见）。请安装 WebView2 Runtime：\nhttps://developer.microsoft.com/microsoft-edge/webview2/\n\n或把 exe 旁的 deepseek-debug.log 发回反馈。", err)
		a.win.Invalidate()
		return
	}
	a.wv = wv
	a.page = wv.Page()
	p := a.page

	// 页面标题变化：同步到窗口标题栏与工具条左侧（对话标题）。
	p.OnPageTitleUpdated(func(e *mygo.TitleEvent) {
		title := strings.TrimSpace(e.Title)
		if title != "" {
			a.title = title
			a.loading = false // 页面已就绪，撤下载入提示
			a.win.SetTitle(title)
			noteSession(a.currentURL, title)
			a.win.Invalidate()
		}
	})

	// 注入玻璃脚本：PreloadScript 之外再用 Eval 在页面主世界执行一遍
	// （PreloadScript 路径实测未生效；Eval 直达 evaluateJavaScript）。
	// 脚本幂等，重复注入安全。
	injectGlass := func() {
		evalAsync(p, preload, func(_ any, err error) {
			if err != nil {
				log.Printf("注入玻璃脚本失败: %v", err)
			}
		})
	}

	// 导航完成：注入脚本 + 记住最后所在的会话页与最近会话，下次启动恢复。
	p.OnDidNavigate(func(url string) {
		a.currentURL = url
		injectGlass()
		if isSessionURL(url) {
			noteSession(url, a.title)
			saveState()
		}
	})
	// 导航失败：亮出错误（加载文字消失后不再默默留白）。
	p.OnDidFailLoad(func(e *mygo.LoadError) {
		log.Printf("页面加载失败: %v", e)
		if a.title == "" {
			a.loading = false
			a.loadErr = fmt.Sprintf("页面加载失败：%v\n\n请检查网络后重开窗口重试；\n或把 exe 旁的 deepseek-debug.log 发回反馈。", e)
			a.win.Invalidate()
		}
	})
	// 诊断探针（仅 Windows）：4s/10s 记录页面状态并把 webview 截图存到
	// exe 旁，白屏问题靠日志 + 截图定位（正常运行开销可忽略）。
	if runtime.GOOS == "windows" {
		probe := func(tag string) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			res, err := p.EvalContext(ctx, `JSON.stringify({ready: document.readyState, url: location.href, title: document.title, bodyLen: document.body ? document.body.innerHTML.length : -1, text: document.body ? document.body.innerText.slice(0, 60) : '', strength: window.__mygoGlassInit, plat: window.__mygoPlatform, veil: !!document.getElementById('__mygo-veil'), drg: !!document.getElementById('__mygo-dragbar'), gerr: window.__mygoGlassErr || ''})`)
			cancel()
			log.Printf("PROBE[%s]: err=%v res=%v", tag, err, res)
			if png, err2 := a.wv.CapturePage(); err2 == nil && len(png) > 0 {
				if exe, e := os.Executable(); e == nil {
					_ = os.WriteFile(filepath.Join(filepath.Dir(exe),
						"deepseek-screen-"+tag+".png"), png, 0o644)
				}
			} else {
				log.Printf("PROBE[%s] 截图失败: %v", tag, err2)
			}
		}
		time.AfterFunc(4*time.Second, func() { probe("4s") })
		time.AfterFunc(10*time.Second, func() { probe("10s") })
	}
	// SPA 会话切换是 pushState，不触发 OnDidNavigate；侧边栏链接才是
	// 「最近会话」的权威来源。每 3 秒读一次地址与侧边栏会话链接：
	// 地址变化时记入最近列表，侧边栏新会话并入列表尾部。
	w := a.win
	go func() {
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for range tick.C {
			if w.IsDestroyed() {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			res, err := p.EvalContext(ctx, `JSON.stringify({href: location.href, links: (function(){ var out = [], seen = {}; var els = document.querySelectorAll('a[href*="/a/"]'); for (var i = 0; i < els.length && out.length < 20; i++) { var u = els[i].href; var t = (els[i].textContent || '').trim().slice(0, 40); if (!seen[u] && t) { seen[u] = 1; out.push({u: u, t: t}); } } return out; })()})`)
			cancel()
			if err != nil {
				continue
			}
			s, _ := res.(string)
			if s == "" {
				s = fmt.Sprintf("%v", res)
			}
			var payload struct {
				Href  string        `json:"href"`
				Links []scrapedLink `json:"links"`
			}
			if json.Unmarshal([]byte(s), &payload) != nil {
				continue
			}
			changed := false
			if payload.Href != "" && payload.Href != a.currentURL {
				a.currentURL = payload.Href
				if isSessionURL(payload.Href) {
					noteSession(payload.Href, a.title)
					changed = true
				}
			}
			if mergeScraped(payload.Links) {
				changed = true
			}
			if changed {
				saveState()
				if a.win != nil && !a.win.IsDestroyed() {
					a.win.Invalidate()
				}
			}
		}
	}()
	// 首屏兜底：延迟补发一次，覆盖 SPA 慢挂载；脚本幂等。
	// 尽早注入玻璃脚本：页面首帧前就带上保存的玻璃状态，避免启动后
	// 先看到原版、几秒后才"跳"到保存值。脚本幂等（__mygoGlassOn 守卫），
	// 重复注入无副作用；页面尚无 JS 上下文时 Eval 报错，静默重试即可。
	for _, ms := range []int{50, 150, 400, 1000, 2500, 5000} {
		ms := ms
		time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
			evalAsync(p, preload, func(_ any, err error) {
				if err != nil && ms >= 2500 {
					log.Printf("注入玻璃脚本失败: %v", err)
				}
			})
		})
	}

	// 调试探针：MYGO_DEBUG_GLASS 置位时把页面状态打到日志。
	if os.Getenv("MYGO_DEBUG_GLASS") != "" {
		dump := func(tag string) {
			res, err := p.Eval(`JSON.stringify((() => { const c = document.querySelector('[data-mygo-composer]'); const sc = window.__mygoScrollEl; const dist = sc ? sc.scrollHeight - sc.scrollTop - sc.clientHeight : document.documentElement.scrollHeight - window.scrollY - window.innerHeight; return {compact: document.documentElement.hasAttribute('data-mygo-compact'), h: c ? Math.round(c.getBoundingClientRect().height) : -1, dist: Math.round(dist)}; })())`)
			log.Printf("GLASS_COMPACT_%s: err=%v res=%v", tag, err, res)
		}
		time.AfterFunc(15*time.Second, func() {
			res, err := p.Eval(`JSON.stringify((() => { const v = document.getElementById('__mygo-veil'); return {faded: (window.__mygoGlassStats||{}).faded, veilOp: v ? v.style.opacity : '', veilCol: v ? v.style.backgroundColor : '', strength: window.__mygoGlassInit}; })())`)
			log.Printf("GLASS_STARTUP: err=%v res=%v", err, res)
		})
		time.AfterFunc(700*time.Millisecond, func() {
			res, err := p.Eval(`JSON.stringify({on: !!window.__mygoGlassOn, ready: document.readyState, strength: window.__mygoGlassInit})`)
			log.Printf("GLASS_EARLY: err=%v res=%v", err, res)
		})
		time.AfterFunc(18*time.Second, func() {
			_, _ = p.Eval(`(function(){ const sc = document.querySelector('.ds-virtual-list') || document.scrollingElement; sc.scrollTop = 400; window.scrollTo(0, 400); })()`)
		})
		time.AfterFunc(20*time.Second, func() { dump("SCROLLED") })
		time.AfterFunc(22*time.Second, func() {
			_, _ = p.Eval(`(function(){ const ta = document.querySelector('textarea'); if (ta) ta.focus(); })()`)
		})
		time.AfterFunc(24*time.Second, func() { dump("FOCUSED") })
		sample := `const els = document.querySelectorAll('[style*="background-color"]'); let sample = ''; for (const e of els) { const v = e.style.getPropertyValue('background-color'); if (e.style.getPropertyPriority('background-color') === 'important' && v.indexOf('rgba') === 0) { sample = v; break; } }`
		time.AfterFunc(26*time.Second, func() {
			res, err := p.Eval(`JSON.stringify((() => { window.__mygoGlassSetStrength(0.5); ` + sample + ` const v = document.getElementById('__mygo-veil'); return {faded: (window.__mygoGlassStats||{}).faded, veilOp: v ? v.style.opacity : '', veilCol: v ? v.style.backgroundColor : '', sample}; })())`)
			log.Printf("GLASS_V50: err=%v res=%v", err, res)
		})
		time.AfterFunc(28*time.Second, func() {
			res, err := p.Eval(`JSON.stringify((() => { window.__mygoGlassSetStrength(0.85); ` + sample + ` const v = document.getElementById('__mygo-veil'); return {veilOp: v ? v.style.opacity : '', sample}; })())`)
			log.Printf("GLASS_V85: err=%v res=%v", err, res)
		})
	}

	// 页面请求新窗口时：DeepSeek 的链接在当前窗口打开，
	// 其余交给系统浏览器；一律不在应用内另开窗口。
	// 站内判断按 host 精确匹配（deepseek.com 及其子域），
	// 防止 deepseek.com.evil.com 之类伪装链接在应用内加载。
	p.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		if req.URL != "" && isDeepseekHost(req.URL) {
			_ = p.LoadURL(req.URL)
		} else if req.URL != "" {
			go func() {
				if err := mygo.Shell.OpenExternal(req.URL); err != nil {
					log.Printf("打开外部链接失败: %v", err)
				}
			}()
		}
		return nil
	})

	// 关闭窗口不退出：⌘W / 红绿灯关闭只是隐藏窗口，应用驻留
	// Dock 与菜单栏托盘；退出走 ⌘Q 或托盘菜单。
	a.win.OnClose(func(e *mygo.CloseEvent) {
		if a.quitting {
			return
		}
		e.PreventDefault()
		a.hideToTray()
	})

	a.win.Invalidate()
}

// ---------------- 托盘 ----------------

// setupTray 创建菜单栏托盘：左键弹出玻璃弹出层，右键弹出菜单。
func (a *app) setupTray() {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "main",
		Icon:           trayIconPNG,
		IconIsTemplate: true,
		ToolTip:        "XinSeek",
	})
	if err != nil {
		log.Printf("创建托盘失败: %v", err)
		return
	}
	a.tray = tray
	menu := mygo.NewMenu([]*mygo.MenuItem{
		{Label: "显示 XinSeek", Click: func(*mygo.MenuItem, *mygo.Window) { a.toggleVisible() }},
		{Label: "新对话", Click: func(*mygo.MenuItem, *mygo.Window) {
			a.showWindow()
			a.newConversation()
		}},
		{Label: "设置…", Click: func(*mygo.MenuItem, *mygo.Window) { a.openSettings() }},
		mygo.Separator(),
		{Label: "退出 XinSeek", Click: func(*mygo.MenuItem, *mygo.Window) { a.quit() }},
	})
	// 托盘左键：单击弹出玻璃弹出层，双击显示主窗口。Windows 托盘每次
	// 点击都发一次 OnClick（双击连发两次），按时间间隔自行识别双击；
	// 回调可能在后台 goroutine，统一切回主线程（RunOnMain 在主线程上
	// 直接执行，不会死锁）。
	var lastTrayClick time.Time
	var trayClickMu sync.Mutex
	tray.OnClick(func() {
		trayClickMu.Lock()
		dbl := !lastTrayClick.IsZero() && time.Since(lastTrayClick) < 450*time.Millisecond
		lastTrayClick = time.Now()
		trayClickMu.Unlock()
		if dbl {
			mygo.RunOnMain(func() {
				if a.flyout != nil {
					a.closeFlyout()
				}
				a.showWindow()
			})
			return
		}
		mygo.RunOnMain(a.toggleFlyout)
	})
	tray.OnRightClick(func() {
		if a.flyout != nil {
			a.closeFlyout()
		}
		// 只为本次弹出设置菜单，保持左键继续弹出 flyout。
		tray.SetMenu(menu)
		defer tray.SetMenu(nil)
		tray.PopUpMenu()
	})
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { tray.Destroy() })

	// e2e 钩子：自动弹出托盘面板供截图验证（仅 e2e 构建且环境变量置位）。
	if demoFlyoutOnStart {
		time.AfterFunc(3*time.Second, func() {
			if !a.quitting {
				a.toggleFlyout()
			}
		})
	}
	// 调试钩子：MYGO_DEBUG_OPEN_SETTINGS=1 启动 3 秒后自动打开设置窗口
	// 供截图/验收（普通用户不受影响）。
	if os.Getenv("MYGO_DEBUG_OPEN_SETTINGS") != "" {
		time.AfterFunc(3*time.Second, func() {
			if !a.quitting {
				a.openSettings()
			}
		})
	}
}

// initFileLog 把日志写到可执行文件旁的 deepseek-debug.log。文件写手必须
// 排在 stderr 前面：Windows GUI 进程没有控制台，os.Stderr 的写入会失败，
// 而 io.MultiWriter 遇到第一个错误就停止——stderr 在前时文件永远是空的。
func initFileLog() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	lf, err := os.OpenFile(filepath.Join(filepath.Dir(exe), "deepseek-debug.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(io.MultiWriter(lf, os.Stderr))
	log.Printf("---- 启动 %s %s %s/%s ----", appTitle, appVersion, runtime.GOOS, runtime.GOARCH)
}

// webview2Present 检测 WebView2 运行时是否还在：删除 Edge 的清理工具
// 常把它一并移除，依赖它的应用会整体白屏。
func webview2Present() bool {
	for _, dir := range []string{
		`C:\Program Files (x86)\Microsoft\EdgeWebView\Application`,
		`C:\Program Files\Microsoft\EdgeWebView\Application`,
	} {
		if _, err := os.Stat(dir); err == nil {
			return true
		}
	}
	return false
}

func main() {
	if runtime.GOOS == "windows" {
		// 诊断日志只在 Windows 端开：mac 发行版保持干净。Windows 发行
		// 版没有控制台，出问题时靠 exe 旁的 deepseek-debug.log 诊断。
		initFileLog()
	}
	if runtime.GOOS == "windows" && os.Getenv("WEBVIEW2_USER_DATA_FOLDER") == "" {
		// WebView2 要一个可写的数据目录，默认位置可能无权限（如
		// Program Files），引擎会静默不启动。显式指到 LOCALAPPDATA。
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			udf := filepath.Join(la, "DeepSeek", "WebView2")
			_ = os.MkdirAll(udf, 0o755)
			_ = os.Setenv("WEBVIEW2_USER_DATA_FOLDER", udf)
			log.Printf("WebView2 数据目录: %s", udf)
		}
	}
	a := &app{}
	loadState()
	mygo.App.SetMenu(a.menu())
	mygo.App.WhenReady(func() {
		a.startWindow()
		a.setupTray()
		// 启动时注册设置里的全局快捷键（默认空 = 不注册）。
		if err := a.applyGlobalHotkey(); err != nil {
			a.hotkeyErr = err.Error()
			log.Printf("全局快捷键注册失败: %v", err)
		}

		// 点击 Dock 图标时：若无可见窗口则重新显示（隐藏驻留后回来）。
		mygo.App.OnActivate(func(hasVisibleWindows bool) {
			if !hasVisibleWindows && a.win != nil {
				a.showWindow()
			}
		})

		// 兜底：窗口被意外真正关闭时（未知路径），重建窗口而不是
		// 退出应用——mygo 默认最后一个窗口关闭即退出。
		mygo.App.OnWindowAllClosed(func() {
			if a.quitting {
				return
			}
			log.Printf("全部窗口已关闭，重建主窗口")
			time.AfterFunc(500*time.Millisecond, func() {
				if a.quitting {
					return
				}
				a.startWindow()
			})
		})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
