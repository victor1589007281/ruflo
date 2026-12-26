# 单文件 HTML 动图图解（technical-diagrams 配套）

当静态架构图讲不清"几种模式怎么分流、为什么互斥、怎么切换"时，用这份套路做一页
**自包含 HTML 动图**：内联 CSS / SVG / JS，无 CDN、无外部字体图片，`file://` 直接可开。
可运行骨架见同目录 `animated-template.html`；实际案例见
`/home/victor/base/gateway/opencode/claude-go-modes-animated.html`。

## 1. 页面结构：标签页场景 + 舞台 + 步骤卡

```
hero（标题 + 一句话结论 + 色系 chips）
sticky tabs（全景 / 轨道 A / 轨道 B / 另一后端 / 互斥与切换 / 执行器形态）
toolbar（暂停/播放 + 速度 0.75× / 1× / 1.5× / 2×）
scene × N：
  scene-head（badge + 标题 + 导语，写清"先看什么再看什么"）
  stage-card > .stage-scroll > svg（viewBox，一个机制一张图）
  steps × 4（step-card 与动画同步高亮，承载完整文字结论）
  mode-cards / note-grid / incident / matrix（参数、对照、边界与误区）
```

- **一个场景只讲一个机制**。不要把所有模式塞进一张图；每个 tab 只保留与该机制相关的节点。
- 每个场景的结论要"脱离动画也能读"：SVG 里的框 + 底部步骤卡 + 对照卡已经构成完整说明，
  动画只是把顺序和冲突演出来。
- 详情放图外卡片 / 表格；SVG 节点标签只留"名称 + 副标题"。

## 2. 语义配色与图形约定

沿用 SKILL.md §1 的色系，但在动图里固定为"轨道主题色"：

| 轨道 / 语义 | 主色 | 浅填充 | 边框 |
|---|---|---|---|
| rc / 控制面 / 入口 | `#2563eb` | `#eff6ff` | `#bfdbfe` |
| bunny / 多 worker | `#ea580c` | `#fff7ed` | `#fed7aa` |
| local / 本地后端 | `#0d9488` | `#f0fdfa` | `#99f6e4` |
| 互斥 / 拒绝 / guard | `#e11d48` | `#fff1f2` | `#fecdd3` |
| 成功 / 释放 / 回传 | `#059669` | `#ecfdf5` | `#a7f3d0` |
| 执行器 / 第三种形态 | `#7c3aed` | `#f5f3ff` | `#ddd6fe` |

动效语法：

- 沿路径移动的小圆角包 = 消息 / turn / SSE 帧；包上写短标签（`消息`、`turn`、`SSE 帧`、`回复`）。
- 红色锁 + 被弹回的包 = 互斥拒绝（`rc_mode_exclusive` / 409）。
- 编号 ①②③ 的包 + 依次点亮的步骤卡 = handoff / 切换顺序。
- 背景虚线、flow-line 虚线流动只做方向提示，不承载唯一信息。

## 3. 运动引擎：SVG path + getPointAtLength

### 3.1 SVG 约定

```html
<!-- 先画路径，再画包（保证包盖在线上） -->
<path id="p-msg" d="M210 141 H590" class="flow-line" stroke="#2563eb"
      marker-end="url(#arr-blue)"/>
<g class="pkt" data-path="p-msg" data-period="3600" data-offset="0">
  <rect x="-30" y="-11" width="60" height="22" rx="11" fill="#2563eb"/>
  <text x="0" y="4" text-anchor="middle" fill="#fff">消息</text>
</g>

<!-- 注意：定位 transform 与 CSS 动画 transform 必须拆成两层 -->
<g transform="translate(258 76)">
  <g class="lockShake">
    <circle cx="0" cy="30" r="38" fill="#fff1f2" stroke="#fecdd3"/>
    <rect x="-13" y="25" width="26" height="21" rx="5" fill="#e11d48"/>
  </g>
</g>
```

- `data-period` 毫秒：一个循环走完全程的时间；`data-offset` 毫秒：错开多个包。
- 所有坐标按 viewBox 用户单位写，包用 `translate(x y)` 平移，所以路径缩放后仍贴合。

### 3.2 JS 骨架

```js
(function () {
  const tabs = [...document.querySelectorAll('.tab')];
  const scenes = [...document.querySelectorAll('.scene')];
  let active = document.querySelector('.scene.active');
  let packets = [];

  function collect(scene) {
    return [...scene.querySelectorAll('.pkt[data-path]')].map(g => {
      const path = scene.querySelector('#' + CSS.escape(g.dataset.path));
      let len = 0;
      try { len = path ? path.getTotalLength() : 0; } catch { len = 0; }
      if (!len) return null;
      return {
        g, path, len,
        period: parseFloat(g.dataset.period || '4000'),
        offset: parseFloat(g.dataset.offset || '0'),
      };
    }).filter(Boolean);
  }

  function update() {
    for (const p of packets) {
      const t = ((simTime + p.offset) % p.period) / p.period;
      const pt = p.path.getPointAtLength(t * p.len);
      p.g.setAttribute('transform', `translate(${pt.x.toFixed(1)} ${pt.y.toFixed(1)})`);
    }
  }

  function activate(name) {
    tabs.forEach(t => t.classList.toggle('active', t.dataset.tab === name));
    scenes.forEach(s => s.classList.toggle('active', s.dataset.scene === name));
    active = document.querySelector('.scene.active');
    packets = collect(active);
    update();
  }
  tabs.forEach(t => t.addEventListener('click', () => activate(t.dataset.tab)));

  let paused = false, speed = 1, last = 0, simTime = 0;
  function applySpeed() {
    document.documentElement.style.setProperty('--step-len', (4.8 / speed) + 's');
    document.documentElement.style.setProperty('--step-total', (19.2 / speed) + 's');
  }
  document.getElementById('togglePlay').addEventListener('click', () => {
    paused = !paused;
    document.body.classList.toggle('paused', paused);
  });
  document.getElementById('speed').addEventListener('change', e => {
    speed = Math.max(0.25, parseFloat(e.target.value) || 1);
    applySpeed();
  });

  function frame(ts) {
    if (!last) last = ts;
    const dt = Math.min(80, ts - last);
    last = ts;
    if (!paused) { simTime += dt * speed; update(); }
    requestAnimationFrame(frame);
  }

  packets = collect(active); applySpeed(); update();
  requestAnimationFrame(frame);
})();
```

### 3.3 步骤卡同步高亮

```css
:root { --step-len: 4.8s; --step-total: 19.2s; }
.step-card {
  animation: stepFocus var(--step-total) linear infinite;
  animation-delay: calc(var(--i) * var(--step-len));
}
@keyframes stepFocus {
  0%, 21% { border-color: var(--accent); background: var(--accent-soft); }
  22%, 100% { border-color: var(--line); background: #fff; }
}
.paused *, .paused *::before, .paused *::after { animation-play-state: paused !important; }
```

`.step-card` 内联 `style="--i:0"` 等；4 张卡 × 每张 4.8s = 19.2s 一个循环，
调速时同时改 JS `speed` 与 `--step-len/--step-total` 即可保持同步。

## 4. 响应式与无障碍

```css
.stage-scroll { overflow-x: auto; }
.stage-scroll svg { display: block; width: 100%; min-width: 920px; height: auto; }
@media (max-width: 1000px) { .scroll-tip { display: block; } } /* ← 左右滑动查看完整动图 → */
```

- `svg` 必须 `role="img"` + `aria-label`；`tabs` 用 `role="tablist"` / `role="tab"` /
  `aria-selected`，`scene` 用 `role="tabpanel"`。
- 手机 390px 下：页面 body 不能横向溢出；只允许 `.tabs` 与 `.stage-scroll` 内部滚动。
- 关键文字不要只放在动画里；暂停按钮文字随状态切换（`⏸ 暂停动画` / `▶ 播放动画`）。
- 可选：`@media (prefers-reduced-motion: reduce)` 时默认暂停。

## 5. 实测踩过的坑

| 坑 | 症状 | 根因 | 解法 |
|---|---|---|---|
| SVG 定位被 CSS 动画吃掉 | 锁图标跑到画布左上角 | CSS `transform` 覆盖 SVG `transform` 属性 | 外层 `<g transform="translate(x y)">` 包内层动画 `<g>` |
| 隐藏场景包不动 | 切到某 tab 后包叠在 (0,0) 或不动 | `display:none` 下 `getTotalLength()` 可能为 0 | 只 collect 当前激活场景，切 tab / resize 重建 |
| 返程线穿过卡片文字 | 虚线路径横穿内容块 | 路径只连首尾，没检查中间经过的区域 | 沿卡片外沿 / 留白走廊走线，起点贴盒子边缘，逐页截图检查 |
| 包压住节点边框 | 包到终点时盖住节点 | 包有宽度，中心到终点时半宽越界 | 路径端点离盒子留出半个包宽，或缩窄包 |
| 长中文标签溢出 SVG 框 | 文字出框 / 看不清 | SVG `<text>` 不自动换行 | 拆成两行 `<text>` 或缩短文案，截图核对 |
| favicon 404 混入 console error | 验收脚本报 1 条资源错误 | 浏览器自动请求 `/favicon.ico` | `<link rel="icon" href="data:image/svg+xml,...">` |
| 预览端口被旧服务占用 | 页面 404 / tab 找不到 | 端口已有进程 | 选空闲端口并先 `curl` 确认 200；结束后按精确 PID kill |
| 截图污染仓库 | git 出现未跟踪图片 | 截图写在仓库目录 | 截图放 `/tmp/...`，验完清理 |

## 6. 验收脚本（桌面 + 手机）

启动预览：

```bash
python3 -m http.server 18999 --bind 127.0.0.1 --directory <html-dir> >/tmp/modes-http.log 2>&1 &
echo $! > /tmp/modes-http.pid
curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18999/<file>.html   # 必须 200
```

Playwright 脚本（全局包在本机 `/home/victor/base/node/lib/node_modules`）：

```js
import { createRequire } from 'node:module';
const require = createRequire('/home/victor/base/node/lib/node_modules/');
const { chromium } = require('playwright');

const browser = await chromium.launch({
  executablePath: '/usr/bin/google-chrome', headless: true,
  args: ['--no-sandbox', '--disable-dev-shm-usage'],
});
const errors = [];
const tabs = ['overview', 'rc', 'bunny', 'local', 'guard', 'executors']; // 按实际场景改

async function check(name, viewport) {
  const page = await browser.newPage({ viewport });
  page.on('pageerror', e => errors.push(`[${name}] ${e.message}`));
  page.on('console', m => { if (m.type() === 'error') errors.push(`[${name}] ${m.text()}`); });
  await page.goto('http://127.0.0.1:18999/<file>.html', { waitUntil: 'load' });
  await page.waitForTimeout(400);

  for (const tab of tabs) {
    await page.click(`.tab[data-tab="${tab}"]`);
    await page.waitForTimeout(300);
    const info = await page.evaluate(() => {
      const s = document.querySelector('.scene.active');
      const svg = s.querySelector('svg');
      return {
        scene: s.dataset.scene,
        svgW: svg ? Math.round(svg.getBoundingClientRect().width) : 0,
        overflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
      };
    });
    if (info.scene !== tab || info.svgW <= 0 || info.overflow !== 0) {
      errors.push(`[${name}/${tab}] bad: ${JSON.stringify(info)}`);
    }
    await page.screenshot({ path: `/tmp/modes-shots/${name}-${tab}.png`, fullPage: true });
  }

  // 动效：包的 transform 必须随时间变化
  await page.click('.tab[data-tab="rc"]');
  const t1 = await page.getAttribute('#scene-rc .pkt[data-path]', 'transform');
  await page.waitForTimeout(600);
  const t2 = await page.getAttribute('#scene-rc .pkt[data-path]', 'transform');
  if (t1 === t2) errors.push(`[${name}] packet not moving`);

  // 暂停：暂停后 transform 冻结
  await page.click('#togglePlay');
  await page.waitForTimeout(150);
  const p1 = await page.getAttribute('#scene-rc .pkt[data-path]', 'transform');
  await page.waitForTimeout(400);
  const p2 = await page.getAttribute('#scene-rc .pkt[data-path]', 'transform');
  if (p1 !== p2) errors.push(`[${name}] packet moved while paused`);
  await page.click('#togglePlay');

  // 调速：2× 时步骤变量减半
  await page.selectOption('#speed', '2');
  const len = await page.evaluate(() =>
    getComputedStyle(document.documentElement).getPropertyValue('--step-len').trim());
  if (len !== '2.4s') errors.push(`[${name}] speed var=${len}`);
  await page.selectOption('#speed', '1');
  await page.close();
}

await check('desktop', { width: 1440, height: 1000 });
await check('mobile', { width: 390, height: 844 });
console.log(JSON.stringify({ errors }, null, 2));
if (errors.length) process.exitCode = 1;
await browser.close();
```

收尾：
- 逐页读截图（桌面 + 手机至少各看 2–3 张），确认无文字重叠、路径不穿内容、包不压节点。
- `kill $(cat /tmp/modes-http.pid)` 停预览服务（用精确 PID，不要 `pkill -f`）；临时文件放 `/tmp` 并清理。
- 交付说明写清：文件路径、每个 tab 讲什么、核心一句话结论。
